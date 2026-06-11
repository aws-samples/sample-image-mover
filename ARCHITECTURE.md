# Architecture

This document describes how `image-mover-operator` is structured at runtime.
It covers the concrete components, their boundaries, and the data flow that
connects them. The why-decisions live in the PRDs (`docs/01-prd-bulk-migration.md`,
`docs/03-shared-engine.md`); this file is the what-decisions: how the code is
organized, what a Reconcile does, where state lives, and which AWS APIs the
operator hits.

The operator is one of three planned consumers of a shared engine library
(`pkg/mover/`). The engine is also reused by the bulk CLI (`cmd/bulk/`),
the scale-out worker binary (`cmd/worker/`), and will be reused by the
self-service product when that lands. Anything that isn't operator-specific
lives in `pkg/mover/`.

## High-level shape

```
                ┌───────────────────────────────┐
                │   MigrationRun (CRD)          │
                │   spec.source / routes / ...  │
                └──────────────┬────────────────┘
                               │ watch
                               ▼
   ┌──────────────────────────────────────────────────────────┐
   │  MigrationRunReconciler  (internal/controller/)          │
   │                                                          │
   │  ""        → Pending     (one-tick observedGeneration)   │
   │  Pending   → Planning    (Planner.Plan)                  │
   │  Planning  → Running     (Runner.Start, async goroutine) │
   │  Running   → Succeeded |─→ poll RunHandle.Snapshot       │
   │              Failed       upload summary, set artifact   │
   │  *spec.pause = true → Paused (cancel handle, hold)       │
   └──────┬────────────────────┬──────────────────────────────┘
          │                    │
   Planner│                    │Runner
   (plan/route/filter/source)  │(run+copy+state+referrers+dest)
          ▼                    ▼
  ┌─────────────────┐   ┌──────────────────────────────────┐
  │  Distribution   │   │  Engine (pkg/mover/run.Engine)   │
  │  registry       │◀──┤  bounded worker pool             │
  │  (HTTP API)     │   │  per-job: copy + referrers       │
  └─────────────────┘   └──────┬─────────────────┬─────────┘
                               │                 │
                  ┌────────────▼────┐  ┌─────────▼─────────┐
                  │  S3 (registry)  │  │  ECR (multi-acct) │
                  │  pull layers    │  │  AssumeRole→token │
                  └─────────────────┘  └───────────────────┘

           ┌────────────────────────────────────────────┐
           │  DynamoDB (state.Store)  ←── persistence   │
           │  S3 summary bucket       ←── artifacts     │
           │  Prometheus /metrics     ←── observability │
           └────────────────────────────────────────────┘
```

Three processes/components, with sharp boundaries:

1. **The reconciler** owns the CRD lifecycle. It never copies bytes. It
   delegates planning to a `Planner` interface and execution to a `Runner`
   interface. Both interfaces have a single production implementation (in
   the same package) and fakes for tests. There are two `Runner`
   implementations selected by `--execution-mode`: `EngineRunner` (in-pod;
   runs the engine in-process) and `ScaleoutEngineRunner` (creates a
   `batch/v1` Job + N worker pods per run — see "Scale-out execution"
   below).

2. **The engine** owns the migration: catalog the source, build a plan,
   dispatch jobs, copy images + referrers, persist state. It's a library
   in `pkg/mover/`. It knows nothing about Kubernetes — the same library
   is consumed by the bulk CLI from a laptop and by the scale-out worker
   binary in pods.

3. **AWS** is where the durable state lives: DynamoDB (per-job state),
   ECR (the migration destination), S3 (summary artifacts). The operator
   pod and worker pods talk to AWS via EKS Pod Identity → AssumeRole into
   per-account roles. Workers reuse the operator's ServiceAccount so the
   IAM trust topology stays a single tree.

## Package layout

```
api/v1alpha1/
  migrationrun_types.go       MigrationRun CRD spec/status

cmd/
  main.go                     operator entrypoint
  bulk/                       image-mover-bulk CLI
  worker/                     scale-out worker binary (/worker in the image)

internal/
  controller/
    migrationrun_controller.go  reconciler + phase machine
    planner.go                  Planner interface + kubePlanner impl
    engine_runner.go            Runner interface + in-pod EngineRunner impl
    scaleout_runner.go          ScaleoutEngineRunner impl (batch/v1 Job + ConfigMap)
    runregistry.go              activeRuns: per-CR PlannedRun + RunHandle
    job_logger.go               logr.Logger → run.Logger adapter
  bulkcli/                    plan/apply/status/report logic for cmd/bulk
  jobsapi/                    read-only HTTP API the dashboard polls for the heatmap (port 8082)

pkg/mover/                    SHARED ENGINE LIBRARY (no k8s deps)
  source/                     Distribution registry client
  dest/                       ECR keychain (Pod Identity → AssumeRole → ecr:GetAuthorizationToken)
  filter/                     name globs, tag globs, age, last-pull predicates
  route/                      source repo → destination registry resolver (YAML rules)
  plan/                       turn (source + filter + route) into deterministic Jobs
  copy/                       crane-based image copier with idempotent destination HEAD
  referrers/                  cosign signature + SBOM + attestation discovery
  run/                        bounded worker pool, retries, classified-error backoff
                              + RunOne() (single-job entrypoint reused by cmd/worker)
                              + WorkerLoop() (claim-driven worker for scale-out)
                              + Pusher (Pushgateway client for worker metrics)
  state/                      JobResult store (in-memory + DynamoDB) + Claim() + manifest API
  summary/                    end-of-run CSV+JSON artifact builder + S3 uploader
  metrics/                    Prometheus collectors

dashboard/
  backend/                    HTTP server, K8s watch, SSE hub, Prometheus proxy,
                              workers/preflight/jobs handlers
  frontend/                   Vite + React SPA (RunsList + RunDetail pages)

deploy/
  helm/image-mover-operator/  operator chart (CRD + Deployment + RBAC + jobs-api Service)
  helm/image-mover-dashboard/ dashboard chart
  helm/distribution/          source registry chart (S3-backed)
  terraform/modules/          AWS resource blueprints

config/                       Kubebuilder-generated CRD + RBAC manifests
```

The cardinal rule: **`pkg/mover/` does not import `internal/controller/` or
`api/v1alpha1/`**. The engine is reusable by the bulk CLI and (eventually)
the self-service product; coupling it to Kubernetes types would defeat that.

## The CRD

`MigrationRun` is the single API object operators interact with. Spec is
immutable post-creation **except** for `spec.pause: true|false`. Status is
written exclusively by the reconciler.

Spec structure (see `api/v1alpha1/migrationrun_types.go`):

- `migrationId` — used as the run's identifier in DynamoDB, S3 paths, logs,
  and metrics.
- `source.url` + `source.authSecretRef` — Distribution registry URL and a
  Secret with `username/password` or `token`.
- `routesConfigMapRef` — ConfigMap holding `routes.yaml` (the source-repo
  → destination-account/region/repo mapping).
- `filters` — repo/tag glob includes/excludes, max age, min last-pull days.
- `concurrency` — worker pool size, per-account ECR push rate, per-source
  pull rate.
- `retries` — max attempts, exponential vs constant backoff, initial/max delay.
- `dryRun` — compute the plan, write `totals.planned`, then stop.
- `disableReferrers` — skip cosign/SBOM/attestation discovery+copy.
- `pause` — the only mutable field. Halts dispatch when true.

Status:

- `phase` — `Pending | Planning | Running | Succeeded | Failed | Paused`.
- `totals` — `planned / succeeded / skipped / failed / inProgress`.
- `summaryArtifactURL` — `s3://...` set on terminal phase.
- `conditions` — standard k8s condition list with types `Planned`, `Running`,
  `Paused`.

## Reconcile lifecycle

`MigrationRunReconciler.Reconcile` is a phase machine. Each call advances
at most one phase. The phases are:

```
""        ─────► Pending     (first observation; sets observedGeneration, requeue)
Pending   ─────► Planning    (run Planner; persist totals.planned)
Planning  ─────► Running     (start engine in goroutine; record handle)
Running   ─────► Succeeded   (engine done, no failures)
                Failed       (engine done, ≥1 failure)
                Paused       (spec.pause flipped to true)
Paused    ─────► Pending     (spec.pause flipped to false; replan)
```

### `"" → Pending`

The CR has just been created (or the controller is seeing it for the first
time after restart). Reconciler sets `phase = Pending`, captures
`observedGeneration`, and requeues immediately.

### `Pending → Planning`

The reconciler calls `Planner.Plan(ctx, mr)`, which returns a `PlannedRun`
containing:

- `Plan` — the deterministic list of `mover.Job` values, with stable
  `Job.ID = sha256(source_ref + dest_ref)` so the same logical migration
  always has the same primary key in DynamoDB.
- `SourceAuth` — `authn.Authenticator` derived from the Secret.
- `SourceInsecure` — `true` when `source.url` is `http://` (so the engine's
  copier doesn't auto-upgrade to HTTPS).
- `MigrationID`, `DisableReferrers` — copied from spec for the engine's logs
  and behavior toggles.

`PlannedRun` is held in `activeRuns` (`internal/controller/runregistry.go`),
keyed by the CR's `NamespacedName`. It does NOT live in the CR's status —
it's an in-process cache. Controller restart loses it, which is intentional:
on restart the reconciler observes Phase=Planning with no cached `PlannedRun`,
sends the CR back to `Pending`, and replans. The engine's resumability
(see "State and resumability") makes this cheap because already-Succeeded
jobs are skipped.

The reconciler writes `status.totals.planned = len(Plan.Jobs)`, sets
condition `Planned=True`, and requeues. If Planner.Plan fails, the CR
transitions directly to `Failed`.

### `Planning → Running`

`Runner.Start(ctx, plannedRun)` is called. The production implementation
(`EngineRunner`) builds a per-CR `copy.Copier` (with the planned run's
`SourceAuth` and the operator's shared destination `Keychain`), a
`referrers.Discoverer` (unless `DisableReferrers`), and a `run.Engine` that
wraps both. It then **kicks off the engine in a goroutine** and returns a
`RunHandle` immediately.

The reconciler stores the handle in `activeRuns` alongside the plan, sets
`phase = Running`, and re-queues with `RequeueAfter: PollInterval` (default 5s).

### `Running → Terminal`

Each Reconcile in the Running phase reads `RunHandle.Snapshot()`, updates
`status.totals.{succeeded,skipped,failed,inProgress}`, and checks
`<-RunHandle.Done()`:

- If Done has fired: derive the terminal phase from the snapshot
  (`Succeeded` if `failed == 0`, else `Failed`), upload the summary artifact
  to S3, set `summaryArtifactURL`, drop the handle from `activeRuns`.
- Otherwise: requeue.

The snapshot itself is updated by a background goroutine inside
`EngineRunner.Start` that polls the engine's state store every 2s for the
plan's job IDs, computing `(succeeded, skipped, failed)` from terminal
JobResults. We poll the store rather than streaming results because the
state is the source of truth — the engine could be in the middle of writing
multiple results in parallel.

### Pause

`spec.pause: true` is the only mutable spec field. The reconciler checks it
on every Reconcile **before** the phase switch:

- If `pause` flips false→true and the CR isn't terminal: drop the
  `RunHandle` from `activeRuns` (which `Cancel()`s the run's context, stops
  the snapshot loop and — in-pod mode — the worker pool's dispatcher).
  Set `phase = Paused`. In-pod mode: in-flight workers complete their
  current copy and exit. Scaleout mode: the K8s Job is **not** deleted;
  worker pods continue draining whatever they've already claimed and
  stop accepting new claims as their leases expire (since the operator
  has dropped its snapshot tracker, the manifest still lives in DDB but
  no operator process is the lifecycle owner). This is intentional —
  pause is a "hold tracking" semantic, not a "kill workers" one.
- If `pause` flips true→false while in `Paused`: send the CR back to
  `Pending` so the planner regenerates a fresh plan. The engine's
  resumability check skips jobs already recorded as Succeeded/Skipped, so
  resuming pays only one DDB GetItem per already-done job.

## Engine internals (`pkg/mover/run`)

`run.Engine` is the heart of the migration. Public API is small:

```go
eng, err := run.NewEngine(copier, store, run.Options{
    Workers:    32,
    Retry:      run.DefaultRetryPolicy(),
    Discoverer: discoverer,    // optional; nil disables referrer copy
    Metrics:    collectors,    // optional; nil disables Prometheus
    Logger:     jobLogger,     // optional; nil disables per-job log lines
})
result := eng.Run(ctx, plan.Jobs)
```

`Run` is single-call. It:

1. Spawns N worker goroutines reading from a shared `chan mover.Job`.
2. Spawns one dispatcher goroutine that pushes jobs onto the channel,
   respecting `ctx.Done()`.
3. Each worker, per job:
   - **Resumability check.** Calls `store.Get(job.ID)`. If the prior result
     is `Succeeded` or `Skipped`, the worker skips the copy and re-records
     the prior result. This is what makes pod-restart and pause/resume
     cheap. `Failed` is NOT honored — failed jobs retry from scratch.
   - **Copy.** `copier.Copy(ctx, job)` does `crane copy`-style work:
     - HEAD the destination tag. If digest matches, return Skipped.
     - Else fetch source manifest + config + layers and push to destination.
   - **Referrers (if Discoverer != nil).** After a successful copy:
     - `discoverer.Discover(ctx, repo, digest)` — finds signatures, SBOMs,
       attestations via three paths (Referrers API, OCI 1.1 fallback tag,
       legacy cosign suffix tags); union and dedup.
     - For each discovered referrer: `copier.CopyReferrer(ctx, ...)`. A
       failed referrer fails the parent JobResult.
   - **Retry.** If the copy or any referrer copy returns a retryable error
     (source 5xx, source throttle, generic network), retry up to
     `Retry.MaxAttempts` with exponential backoff + jitter. Auth and
     not-found errors are terminal.
   - **Persist.** Write the final `mover.JobResult` to `store.Put`. Increment
     atomic counters.
   - **Emit.** Record metrics + log line (both nil-safe).
4. Wait for all workers to drain.
5. Return `Result{Succeeded, Skipped, Failed}`.

The engine never speaks to Kubernetes. The only awareness of "this is part
of a MigrationRun" is via the `migrationId` label on metrics + log fields,
which the operator threads in from the CR.

## Scale-out execution

A single operator pod's NIC bandwidth caps total throughput regardless of
worker count. Once a 50-MiB image is on the wire, more goroutines just
share the same pipe. To scale beyond one pod, the operator can run in
`--execution-mode=scaleout`: the reconciler creates a Kubernetes
`batch/v1` Job per `MigrationRun` and one worker pod per
`spec.concurrency.workers`, each forced onto a distinct node so each pod
gets its own NIC. PRD `docs/04-prd-scale-out.md` is the design record.
The chart default is `in-pod` until the S6 milestone (50,000-image
staging validation) flips it.

```
   Reconciler (operator pod)
       │ Plan
       ▼
   ScaleoutEngineRunner
       │  1. Store.PutManifest(migrationId, jobs)         ── DDB
       │  2. Create ConfigMap (run-config YAML)           ── K8s
       │  3. Create Job parallelism=N completions=N       ── K8s
       │  4. Re-fetch Job, set ConfigMap.OwnerReferences  ── K8s
       │
       ▼ snapshot loop
   Store.GetMany(planIds)  → translate counts → RunSnapshot

   batch/v1 Job (one per MigrationRun)
   ├── pod 1   (node A)  ──┐
   ├── pod 2   (node B)    │ each pod runs cmd/worker:
   ├── pod 3   (node C)    │   1. read /etc/run-config/runconfig.yaml
   └── pod 4   (node D)  ──┤   2. Store.GetManifest(migrationId)
                           │   3. WorkerLoop:
                           │        - Store.Claim(jobID, workerID, lease)
                           │        - if won: RunOne(job)  → Store.Put(JobResult)
                           │   4. exit 0 when a full pass yields zero claims
                           │   5. Pusher.Push() metrics to Pushgateway
                           ▼
                     DynamoDB (manifest + JobResults)
```

**Key building blocks:**

- **`run.RunOne`** — single-job entrypoint extracted from the in-pod
  engine. Used by both the in-pod `Engine.Run` (which is now a thin
  pool wrapper) and `cmd/worker`'s `WorkerLoop`. One implementation,
  two callers.

- **`state.Store.Claim(jobID, workerID, leaseSeconds)`** —
  conditional-write protocol that turns the manifest into a work
  queue. The DDB ConditionExpression accepts the claim only when the
  row has no current claimant, an expired lease, or a matching worker
  refreshing its own claim. Same-worker re-Claim is idempotent; cross-
  worker reclaim only succeeds after the lease expires (default 300s,
  refreshed at lease/3). Terminal Succeeded/Skipped rows are off-limits
  to all claimants.

- **`state.Store.{PutManifest, GetManifest}`** — the run's plan
  serialized as a single JSON blob in a special `manifest:<id>` row
  (400 KiB cap, well below DDB item limit). Workers read it once at
  startup; the snapshot loop reads JobResults via `GetMany(planIds)`.
  Workers never list the table — they walk the deterministic manifest.

- **`run.WorkerLoop`** — the worker's outer loop. Shuffles the
  manifest locally (so concurrent pods don't all hit the same row
  first), iterates calling `Claim`, runs `RunOne` when a claim is won,
  exits cleanly after a full pass with zero claims. A background
  ticker re-Claims every `lease/3` so a long copy doesn't lose its
  lease. The loop emits **no metric** on a rejected claim: a rejection
  because the row is already terminal can't be told apart (from one
  worker's view, across clock-skewed nodes) from a peer finishing the
  job during this run, so counting it as a Skipped image
  double-counted and inflated the metric on multi-worker runs. The
  authoritative Skipped count comes from the reconciler's
  `refreshSnapshot` (a single clock reading all rows); genuine
  resumability skips — where a worker *wins* the claim and finds the
  job already done — are still recorded by `RunOne.checkResumable`.

- **`run.Pusher`** — Prometheus Pushgateway client. Workers don't get
  scraped by Prometheus directly (their lifetime is bounded by the
  copy work, not Prometheus's discovery cadence), so they push every
  `PushInterval` (**3s** — `pkg/mover/run/pushmetrics.go`) grouped by
  `job=migration_id, instance=<pod_name>`. In the reference cluster
  Prometheus scrapes the pushgateway every **15s** (honor_labels on, so
  the pushed `migration_id`/`instance` survive). Pusher returns a no-op
  when the URL is empty so air-gapped clusters drop the dependency
  without a flag dance.

**Pod template highlights** (rendered in `ScaleoutEngineRunner.buildJob`):

- `parallelism` and `completions` both equal `spec.concurrency.workers`.
  This is the K8s "indefinite work queue" shape — N pods drain the
  queue, each exits 0 once, the Job is Complete. Earlier shapes used
  `completions = len(plan.Jobs)`, but K8s would then keep starting
  fresh pods after the queue drained, since each pod's exit 0 only
  counts as one completion. PRD §10 + scaleout_runner.go for context.
- `BackoffLimit: 0`. Pod-level retry is the wrong primitive here —
  the claim/lease protocol re-grants work via a different worker on
  the next pass. A failed worker pod doesn't get restarted by K8s; a
  fresh pod that didn't even exist when the failure happened picks
  up the abandoned claim.
- Hard `PodAntiAffinity` on `kubernetes.io/hostname`, scoped to the
  `imagemover.example.com/migration-id` label so concurrent runs can
  share nodes. Two workers on the same node share the NIC and give
  zero scale-out — non-negotiable per PRD §6.10.
- Workers reuse the operator's `ServiceAccount`. Same Pod Identity
  association → same IAM role → same ECR/DDB access. No new IAM
  resources required.
- Source-creds Secret mounts at `/etc/source-creds/` mode 0444 (so
  the worker's non-root UID 65532 can read it; Secret volumes mount
  as root:root regardless of `runAsUser`).
- `TTLSecondsAfterFinished: 3600` so completed Jobs and their
  ConfigMaps GC themselves an hour later.

**Resumability under scale-out:**

The dashboard's resumability smoke (`hack/smoke/scenario-resumability.sh`)
kills the operator pod mid-run. With scale-out, that doesn't kill the
workers — the K8s Job is owned by the apiserver, not the operator
process. The new operator pod re-attaches via the snapshot loop, sees
the run's existing `RunSnapshot` from DDB, and waits for the workers
to finish. The same property holds for individual worker pod kills
(claim lease expires → another worker picks up the job).

**The jobs API** (`internal/jobsapi`). The dashboard's per-job
heatmap needs per-row state, which lives in DynamoDB. Rather than
giving the dashboard its own AWS SDK + Pod Identity, the operator
exposes a minimal read-only HTTP API on `:8082`:

```
GET /api/jobs/{migration_id}
→ { migrationId, counts:{planned, pending, ...}, jobs:[{id, source, dest, status, ...}] }
```

The handler calls `Store.GetManifest` + `Store.GetMany` and zips the
results. The chart creates a ClusterIP Service named after the
operator on port 8082; the dashboard's `--jobs-api-url` flag points
at it. Disabled with `controller.jobsAPI.enabled=false` in the chart
for air-gapped installs without the dashboard.

## State and resumability

Per-job durable state lives in DynamoDB (`pkg/mover/state.DynamoDB`). The
table has a single string partition key `id` (the deterministic
`Job.ID = sha256(source_ref|dest_ref)`). Schema is intentionally minimal —
one item per job, last-write-wins, no secondary indexes. Cross-product
idempotency is built into this design: bulk and self-service compute the
same `Job.ID` for the same logical migration, so they share state for free.

`Store` interface:

- `Put(JobResult)` — upsert.
- `Get(id)` — single-item lookup; the resumability fast path.
- `GetMany(ids)` — batched lookup; what the snapshot poller uses to read
  only this run's jobs without scanning the whole table.
- `List()` — full table scan; reserved for offline reporting via
  `image-mover-bulk report`. Filters out `kind="manifest"` rows.
- `Claim(id, workerID, leaseSeconds, now)` — conditional-write that
  awards the row to a worker for the lease duration. The scale-out
  worker's outer loop. Same-worker re-Claim refreshes the lease;
  cross-worker reclaim is denied until the lease expires.
- `PutManifest(migrationID, jobs)` / `GetManifest(migrationID)` —
  store + read the run's plan as a single JSON blob (400 KiB cap)
  under a `manifest:<id>` partition key. Workers in scale-out mode
  read this once at startup.

The in-memory `Memory` backend implements the same interface for tests and
for short bulk runs; the DynamoDB backend is the production setting. The
manifest API enforces deep-copy semantics so callers can mutate the
returned slice without trampling stored state.

Resumability properties:

- **Operator pod restart mid-run (in-pod mode).** New pod observes
  Phase=Running, finds no `RunHandle` in its (empty) activeRuns, sends
  the CR back to Pending, replans. The engine's per-job
  `checkResumable` skips already-Succeeded jobs via `store.Get`. Cost:
  one GetItem per planned job; no double-copies.
- **Operator pod restart mid-run (scaleout mode).** Workers don't
  notice — the K8s Job is owned by the apiserver, not the operator
  process. The new operator pod's `ScaleoutEngineRunner.Start`
  re-runs the manifest write (`PutManifest` is idempotent) and
  Job/ConfigMap creates (`apierrors.IsAlreadyExists` is treated as
  success), then re-attaches the snapshot loop. Workers continue
  claiming and executing jobs throughout. Validated by
  `hack/smoke/scenario-resumability.sh`.
- **Worker pod restart mid-claim (scaleout mode).** The dead pod's
  active claim sits with `claimed_at` in the past. The K8s Job
  controller doesn't restart it (BackoffLimit=0), but the lease
  expires after 300s and the next worker pass picks the row up via
  `Claim`. No double-copies because `RunOne`'s resumability check
  consults `store.Get` first.
- **Pause/unpause.** In-pod: drops the handle, replans on resume.
  Scaleout: same handle drop, plus the snapshot loop's context cancel
  takes the lifecycle down. Workers continue running on resume; their
  `Claim` calls just stop succeeding because the cancelled run never
  refreshes the manifest.
- **CR delete.** Reconciler sees NotFound, drops activeRuns entry. The
  active run's context is cancelled, workers wind down, no further state
  writes. Existing DDB rows are NOT deleted — that's a separate operator
  concern (the bulk CLI's `cleanup`-style tooling).

## Auth model

The operator pod runs with **EKS Pod Identity** wired to a single IAM role
(`image-mover-operator`). That role has three categories of permissions:

1. **DynamoDB R/W** on the engine state table (in the operator account).
2. **S3 R/W** on the summary bucket, scoped to keys under
   `image-mover/<migration_id>/`.
3. **`sts:AssumeRole` + `sts:TagSession`** on a list of per-destination-account
   roles — typically named `image-mover` in every destination account.

**Source registry auth** is a per-CR Kubernetes Secret. The planner reads
`{username,password}` or `{token}` and produces a `go-containerregistry`
`authn.Authenticator` that flows into the per-CR `copy.Copier`.

**Destination ECR auth** is a per-(account,region) cached Bearer token.
The flow per destination account (handled by `pkg/mover/dest.AssumeRoleProvider`):

1. `sts:AssumeRole` (with `sts:TagSession`, required by Pod Identity-injected
   session tags) into `arn:aws:iam::<dest-account>:role/image-mover`.
2. `ecr:GetAuthorizationToken` using the assumed-role credentials.
3. Decode the base64 `AWS:<password>` to get the registry password.
4. Cache by `(account, region)`, refresh ~15 min before expiry.

The destination role's trust policy is pinned to the operator role's ARN,
optionally with an `sts:ExternalId` condition equal to Pod Identity's
auto-injected externalId
`<region>/<operator-account>/<cluster-name>/<namespace>/<service-account>`.
Without the externalId condition, any principal in the operator account that
gains `sts:AssumeRole` on the destination ARN could use it; with it, only
the specific Pod Identity association can.

## Routing and filtering

Each MigrationRun references a ConfigMap holding `routes.yaml`:

```yaml
default:
  account: "111111111111"
  region: "us-west-2"
  dest_repo_template: "{source_repo}"
rules:
  - match: "team-payments/*"
    account: "222222222222"
    region: "us-east-1"
  - match: "infra/*"
    account: "111111111111"
    region: "us-west-2"
    dest_repo_template: "platform/{source_repo}"
```

`pkg/mover/route` parses + validates the file, supports hot-reload (the
operator's reconciler doesn't use it; the bulk CLI's `plan` mode does for
local routes files). First-match-wins; falls back to `default`.
`dest_repo_template` supports the placeholder `{source_repo}`.

Glob semantics are `path.Match` — `*` does NOT cross `/`. So
`"team-payments/*"` matches `team-payments/api` but not
`team-payments/api/v2`. Use multiple rules for nested layouts.

Filtering happens in the planner in two stages:

1. **Names stage** (cheap, no network): repo + tag globs from
   `spec.filters.{includeRepos,excludeRepos,includeTags,excludeTags}`.
2. **Metadata stage** (after HEAD): age + last-pull-time predicates from
   `spec.filters.{maxAgeDays,minLastPullDays}`. `last_pull_at` requires a
   Distribution access-log pipeline; if absent, the predicate degrades to
   "admit with warning" rather than dropping every image.

The two-stage split avoids fetching manifests for tags that name globs
would have rejected — important for catalogs with many tags per repo.

## Referrer model (cosign sigs, SBOMs, attestations)

A copy of an image manifest copies only that manifest and its layers.
Cosign signatures, SBOMs, and attestations are **separate manifests** with
their own digests; they are not transitively pulled in.

`pkg/mover/referrers.Discoverer` runs three discovery paths in parallel
and unions the results, deduped by digest:

1. **OCI Referrers API** — `GET /v2/<repo>/referrers/<digest>` returns an
   image index of every manifest with `subject.digest == <digest>`. The
   modern standard (Distribution v3+, ECR, ghcr).
2. **OCI 1.1 fallback tag** — `sha256-<hex>` (no suffix). Modern signers
   (cosign 2.x) push an OCI image index here too, in case the registry
   doesn't implement the Referrers API. Walk the index manifest's `manifests`
   list to enumerate referrers.
3. **Legacy cosign suffix tags** — `sha256-<hex>.{sig,sbom,att}`. Older
   cosign versions (pre-OCI-1.1). Each suffix HEADs to find one referrer.

Per discovered referrer, `copy.CopyReferrer` pushes the manifest to the
parent's destination repo (preserving `subject` so the relationship survives
the migration). A failed referrer fails the parent JobResult — signatures
shouldn't silently get left behind. Set `spec.disableReferrers: true` to
opt out (debugging only — confirms the security implications first).

## Observability

### Metrics

`pkg/mover/metrics.Collectors` exposes Prometheus collectors that the engine
records to per-job. The operator's `cmd/main.go` registers them with
controller-runtime's metrics registry, which serves them on `/metrics`:

- `image_mover_jobs_total{status, dest_account}`
- `image_mover_bytes_copied_total{dest_account}`
- `image_mover_job_duration_seconds{status}` (histogram)
- `image_mover_filter_skipped_total{filter}`
- `image_mover_throttle_total{dest_account}` — 429s observed *from* upstream registries (ECR or source)
- `image_mover_rate_limited_total{kind, dest_account}` — worker-side waits inserted by the engine's own limiters; kind ∈ dest|source. Distinct from `throttle_total`: `rate_limited_total` climbs *before* a request is made, `throttle_total` climbs *after* one comes back 429.
- `image_mover_destination_auth_refresh_total{account, result}`
- `image_mover_referrers_total{kind, status}` — kind ∈ signature|sbom|attestation|other
- `image_mover_referrer_discovery_total{method}` — method ∈ referrers_api|tag_scheme|fallback_tag|none
- `image_mover_bulk_run_progress{migration_id}` — gauge 0.0–1.0

All `Record*` methods on `*Collectors` are nil-safe so call sites don't
have to check.

### Logs

Per-job structured logs are emitted via the `run.Logger` interface. The
operator-side `jobLogger` adapter (in `internal/controller/job_logger.go`)
wraps a controller-runtime `logr.Logger` with `migration_id=<id>` so every
line is correlatable. One log line per job terminal transition, including
skipped-via-resumability. Format:

```
{"level":"info","msg":"job","migration_id":"bulk-2026-05-cutover",
 "job_id":"abcd...","source":"src/r:tag","dest":"...:v1",
 "status":"Succeeded","attempt":1,"duration_sec":3.2,"bytes":12345}
```

### Summary artifact

On terminal phase, the reconciler reads every JobResult in the run via
`store.GetMany(planJobIDs)`, builds a CSV (frozen column order; auditors
depend on it) and a JSON document, and uploads both to S3 under
`s3://<summary-bucket>/image-mover/<migration_id>/{summary.csv, summary.json}`.
The JSON URL goes into `status.summaryArtifactURL`. Upload failure is logged
but does not roll back the terminal transition — the artifact is a
nice-to-have, the CR status is the source of truth.

## Concurrency and rate limits

`run.Engine` runs N goroutines over a shared `chan mover.Job`. N comes from
`spec.concurrency.workers` (default 32). The dispatcher closes the channel
when ctx cancels OR every job has been pushed; workers drain remaining work
and exit. There is no internal queue beyond the channel — the engine is
pure-streaming.

On top of the worker pool, two `golang.org/x/time/rate` token buckets gate
work *before* it reaches a registry:

- **Per-destination-account push limiter** —
  `spec.concurrency.perDestAccountPushesPerSec`, default 8. The engine
  lazy-creates one `*rate.Limiter` per `Job.DestAccount`; both `Copy` and
  every `CopyReferrer` consume a token before invoking the copier. Default
  comes from AWS's documented `PutImage` quota of 10 TPS per account/region —
  the 8 leaves 20% headroom for retries to flow through without immediately
  re-tripping ECR's throttler.
- **Per-source pull limiter** — `spec.concurrency.perSourcePullsPerSec`,
  default 0 (unlimited). A single global limiter on the `Engine` instance,
  sized to gate logical pull operations summed across destinations.
  Distribution doesn't publish a quota, so off-by-default is correct.

Both limiters use a burst size of `max(1, rate/2)` so a fleet of workers
ramping up at once can't drain a full second's worth of tokens before the
bucket starts refilling. Setting either field to `0` allocates no limiter
at all (no goroutine cost, no map). When a wait is non-zero, the engine
records `image_mover_rate_limited_total{kind, dest_account}` so operators
can see whether the cap is biting.

The limiters are constructed in `NewEngine` from `Options`. Each
`MigrationRun` gets its own `Engine`, so the limiter state resets on
pause/resume — that's intentional, since unpause replans from spec and a
freshly-tuned `perDestAccountPushesPerSec` should take effect immediately.

## Resumability boundary cases

A few subtle properties worth knowing:

- **Job.ID is content-addressed.** If a source tag is rebuilt with new
  layers but kept at the same `(repo, sha256:digest)` pair, Job.ID is
  unchanged and the engine sees it as the same logical migration. If a tag
  is moved to point at a *different* digest, Job.ID changes — the new
  digest produces a new ID, so the new image is migrated even if the tag
  name is identical to a previously-migrated one.
- **Cross-product idempotency.** Both the bulk operator and (eventually)
  the self-service product write to the same DynamoDB table with the same
  Job.ID formula. A self-service request that targets an image the bulk
  operator already migrated short-circuits at the engine's resumability
  check — no re-copy, no double-charge.
- **Failed retries cost an HTTP HEAD.** When a job is retried (failed
  previously, or this is a fresh run for a previously-Succeeded image),
  the copier always HEADs the destination first. If the digest matches,
  the copy returns Skipped without transferring layers.

## What's intentionally not in here

- **A queue.** The engine processes the plan in a single pass over the
  channel. There's no priority queue, no deduplication queue, no
  scheduler — DynamoDB is the only durable structure.
- **A leader election fight.** The operator runs single-replica by default
  (controller-runtime supports leader election if HA is ever enabled, but
  the chart's default is `replicaCount: 1`). Two operators reconciling the
  same CR would both try to plan and start engines; the AssumeRole-cached
  destination Keychain and the deterministic Job.ID would prevent
  double-pushes, but the CR's status would oscillate.
- **An admission webhook.** The CRD has OpenAPI validation
  (`+kubebuilder:validation` markers); we don't run a separate validating
  webhook. This means cross-field validation (e.g., `disableReferrers`
  combined with `pause`) is left to the reconciler.
- **Operator-side garbage collection.** Old MigrationRun CRs accumulate.
  The chart doesn't ship a TTL or a GC controller — operators are expected
  to `kubectl delete migrationrun ...` by hand or wire a CronJob.
