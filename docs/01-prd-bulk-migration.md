# PRD — `image-mover-bulk`

**Status:** Draft v0.1
**Owner:** Platform / Container Registry team
**Last updated:** 2026-05-19

> Read [`00-overview.md`](00-overview.md) and [`03-shared-engine.md`](03-shared-engine.md) first. This PRD assumes the shared engine, multi-account ECR routing, EKS Pod Identity auth, and crane-as-library copy mechanism are already understood.

---

## 1. Summary

`image-mover-bulk` is a **CLI** that drives a **one-time, large-scale migration** of every relevant image from a self-hosted Distribution registry to multiple destination ECR private registries spread across multiple AWS accounts. It is run by the platform team during the cutover window and is reused for **scheduled top-up runs** until the source registry can be decommissioned.

The actual copying is done by **`image-mover-operator`**, a Kubebuilder-based controller that reconciles a `MigrationRun` custom resource. The CLI's job is to read a `migration.yaml`, expand it into one or more `MigrationRun` CRs, apply them to the cluster, and (optionally) follow status until they complete. `image-mover-self-service` (see [`02-prd-self-service.md`](02-prd-self-service.md)) does **not** use this operator — it runs the shared engine library in-process so the user's IAM identity reaches ECR. Both products share the engine *library*, not the controller.

This separation between CLI and controller (for bulk) matters because:
- The cutover takes days; the work cannot be tied to a CLI process that the operator's laptop might disconnect from.
- `kubectl get migrationruns` becomes the durable status surface, not a one-off pod's logs.
- The controller is the natural place to enforce per-account ECR rate limits for bulk traffic. Self-service has its own rate limiters; quota is split statically between the two (see §11).

## 2. Goals

| # | Goal | Why it matters |
| --- | --- | --- |
| G1 | Migrate >1000 repos / >10 TB from Distribution to ECR within an operator-defined window | This is the entire reason the project exists. |
| G2 | Make every run **filterable, resumable, and idempotent** | A 10 TB run will be interrupted; restarting must not re-push everything or duplicate work. |
| G3 | Route each repo to the correct destination AWS account/region | Multi-account topology is non-negotiable. |
| G4 | Provide rich observability so the operator knows what's done, what's pending, and what's failing | Without this, "are we done yet?" is unanswerable. |
| G5 | Use ECR's create-on-push + repository creation templates exclusively | Ensures encryption, scanning, lifecycle, and tagging are consistent and policy-controlled — no per-repo drift. |
| G6 | Carry over **signatures, SBOMs, and attestations** for every migrated image | Verification (cosign, policy controllers, SLSA checks) must keep working after cutover. Re-signing or re-generating these is out of scope and would be a regression. |

## 3. Non-goals

- A web UI. Bulk runs are driven from the CLI, configured via YAML.
- Self-service workflows for individual developers — that is a separate product.
- Reading/writing OCI artifacts other than container images in v1.
- Deleting source-registry data after migration. The source remains read-only until the platform team decommissions it manually.
- The CLI itself does not copy images. All copy work lives in the controller. The CLI is a thin client.

## 4. Users and primary use cases

**Primary user:** Platform engineer / SRE running the cutover.

**Use cases:**

1. **Initial cutover** — drain >90% of the source registry into ECR over a multi-day run by submitting a `MigrationRun` CR; the operator copies, retries, and reports progress on the CR status.
2. **Scheduled top-up** — a `CronJob` (managed by the platform team's GitOps repo) runs `image-mover-bulk plan-and-apply` nightly to catch new pushes; each run is its own `MigrationRun`.
3. **Targeted re-run** — re-migrate a specific subset (e.g., one team's namespace) by submitting a scoped `MigrationRun` after a routing or filter change.
4. **Dry-run / audit** — produce a `MigrationPlan` artifact showing exactly what *would* be migrated, with no CR submission; reviewed by the operator before they apply.

## 5. User stories

- *As a platform engineer*, I can write a `migration.yaml`, run `image-mover-bulk apply -f migration.yaml`, and the CLI submits a `MigrationRun` CR and watches it to completion.
- *As a platform engineer*, I can re-run a previous migration ID and have already-migrated images detected and skipped automatically (the controller deduplicates against DynamoDB state).
- *As a platform engineer*, I can run `image-mover-bulk plan -f migration.yaml` and review a plan artifact (CSV + JSON) without submitting a CR.
- *As a platform engineer*, I can scope a run to one team's namespace via filter overrides on the CLI without editing the YAML.
- *As a platform engineer*, I can run `kubectl get migrationruns` and `kubectl describe migrationrun <name>` to see status without involving the CLI at all.
- *As a platform engineer*, I can watch Prometheus metrics + structured logs from the controller in real time and answer "what's done, what's failing, what's left" at any moment.
- *As a security/compliance reviewer*, I can audit a finished run and see, per image: source ref, destination ref, account ID, digest, byte count, duration, and outcome.

## 6. Functional requirements

### 6.1 Configuration

A single YAML config file is the source of truth:

```yaml
# migration.yaml
migration_id: "bulk-2026-05-cutover"   # used for state-store grouping; required

source:
  url: "https://registry.internal.example.com"
  auth_secret: "image-mover/source-creds"   # K8s secret name (basic auth)

routes_file: "/etc/image-mover/routes.yaml"  # see shared engine doc

filters:
  include_repos: ["team-*/*", "infra/*"]
  exclude_repos: ["*/sandbox/*", "scratch/*"]
  include_tags:  ["v*", "release-*", "main", "latest"]
  exclude_tags:  ["*-tmp", "*-rc-*"]
  max_age_days: 365     # skip images whose config.created is older than this
  min_last_pull_days: 90 # skip images not pulled in the last N days (sourced from Distribution access logs — see §9)

concurrency:
  workers: 32
  per_dest_account_pushes_per_sec: 8
  per_source_pulls_per_sec: 32

state:
  backend: "dynamodb"
  table:   "image-mover-state"

retries:
  max_attempts: 5
  backoff: "exponential"
  initial_delay: "5s"
  max_delay: "5m"

dry_run: false
```

CLI flags override any field for ad-hoc runs (e.g., `--filters.include_repos=team-payments/*`).

### 6.2 CLI commands

- `image-mover-bulk plan -f migration.yaml` — read the YAML, contact the source registry, apply filters, resolve routes, and print a plan artifact (CSV + JSON to stdout or a configured S3 bucket). No CR submission. The controller is not involved.
- `image-mover-bulk apply -f migration.yaml [--watch]` — submits a `MigrationRun` CR built from the YAML. With `--watch`, follows the CR's status to completion and exits non-zero on failure (suitable for CI/CronJob exit codes).
- `image-mover-bulk status <migration_id>` — prints the latest CR status (alias for `kubectl describe migrationrun`, included for ergonomics).
- `image-mover-bulk report <migration_id>` — produces the final summary artifact (CSV + JSON) by reading the controller's DynamoDB state for that run.

The CLI authenticates to the cluster via the operator's normal kubeconfig. It does **not** need AWS credentials — the controller has those.

### 6.3 `MigrationRun` CRD (controller contract)

The CRD is owned by `image-mover-operator` and consumed by `image-mover-bulk` only. (Self-service does not submit `MigrationRun` CRs — see §11.) Sketch:

```yaml
apiVersion: imagemover.example.com/v1alpha1
kind: MigrationRun
metadata:
  name: bulk-2026-05-cutover
spec:
  migrationId: "bulk-2026-05-cutover"
  source:
    url: "https://registry.internal.example.com"
    authSecretRef: { name: "source-creds", namespace: "image-mover" }
  routesConfigMapRef: { name: "image-mover-routes", namespace: "image-mover" }
  filters:
    includeRepos: ["team-*/*", "infra/*"]
    excludeRepos: ["*/sandbox/*"]
    includeTags:  ["v*", "release-*", "main", "latest"]
    maxAgeDays: 365
    minLastPullDays: 90
  concurrency:
    workers: 32
    perDestAccountPushesPerSec: 8
    perSourcePullsPerSec: 32
  retries:
    maxAttempts: 5
    backoff: exponential
    initialDelay: "5s"
    maxDelay: "5m"
  dryRun: false
status:
  phase: Running          # Pending | Planning | Running | Succeeded | Failed | Paused
  startedAt: "..."
  completedAt: null
  totals:
    planned: 4321
    succeeded: 1980
    skipped: 142
    failed: 3
    inProgress: 16
  conditions: [...]       # standard k8s condition list
  summaryArtifactURL: "s3://.../bulk-2026-05-cutover/summary.json"
```

Status fields are updated by the controller; `spec` is immutable after creation except for an explicit `pause: true` field (operational control). The controller also sets owner references so deleting a `MigrationRun` cascades to any per-job tracking objects it creates.

### 6.4 Plan generation (CLI side)

1. Catalog the source registry (`/v2/_catalog` paginated).
2. For each repo, list tags (`/v2/<name>/tags/list` paginated).
3. Apply name and tag filters.
4. For each surviving (repo, tag) pair, HEAD the manifest to capture its digest. (Cheap; avoids fetching layers.)
5. Apply age and last-pull-time filters using manifest config and (where available) Distribution access logs — see §9 open question on last-pull data source.
6. Resolve the destination via the routes file → produce `Job{Source, Dest, DestAccount, DestRegion}`.
7. Compute deterministic `Job.ID = sha256(source_ref + dest_ref)`.
8. Emit the plan.

### 6.5 Apply (controller side)

When a `MigrationRun` CR is created, the controller's reconciler:

1. Sets `status.phase = Planning`, regenerates the plan from the spec (same algorithm as §6.4 — the controller does not trust a plan computed by the CLI).
2. Sets `status.phase = Running`, dispatches plan entries to its bounded worker pool.
3. For each `Job`:
   - Look up `state[Job.ID]` in DynamoDB. If `Succeeded` or `Skipped`, count it as done and continue.
   - HEAD the destination manifest. If digest matches, mark `Skipped (already-present)`.
   - Acquire a token from the per-destination-account rate limiter.
   - Use crane (as a library) with the source + destination keychains to copy.
   - Persist `JobResult` to DynamoDB.
   - On error: classify (network, auth, ECR-quota, manifest-invalid, missing-creation-template) and apply the retry policy.
4. Periodically updates `status.totals` and emits Kubernetes events on phase transitions.
5. On terminal success/failure: writes the summary artifact to S3, sets `status.phase` and `status.summaryArtifactURL`, fires a final event.

If the controller pod restarts mid-run, reconciliation resumes naturally: the next `Reconcile` call sees the CR, replays the plan, and DynamoDB tells it which jobs are already done.

### 6.6 Referrer migration

Every image job also migrates the image's associated referrers (cosign signatures, SBOMs, attestations) using the engine's discovery + copy logic — see `03-shared-engine.md` §"Associated artifacts". Operationally:

- The plan artifact lists the parent image; referrer counts are reported per-job in the apply-time summary, not in the plan (since referrer existence requires querying the source).
- A parent image job is only marked `Succeeded` when the image and all its referrers reach terminal success; a failed referrer fails the parent (with retries).
- A spec field `disableReferrers: true` disables this for debugging; using it requires confirming the security implications in the runbook.

### 6.7 Failure classes that must be handled explicitly

| Failure | Behavior |
| --- | --- |
| ECR `RepositoryNotFoundException` despite create-on-push | Surface as a hard error referencing the missing repository creation template namespace; do not retry. |
| ECR throttling (`ThrottlingException`, `LimitExceededException`) | Backoff + retry; emit `image_mover_throttle_total{account}` metric. |
| Source 5xx | Backoff + retry. |
| Source 401/403 | Refresh source token; if still failing, fail fast and stop the run. |
| ECR auth token expiry mid-copy | The Pod-Identity-backed keychain refreshes the token automatically; surface only if `ecr:GetAuthorizationToken` itself fails. |
| Crane partial-blob upload failure | Crane retries layers internally; if it gives up, mark job `Failed`, leave partial blobs (ECR's incomplete-upload lifecycle handles cleanup). |

### 6.8 Observability

- Prometheus metrics from the shared engine (see `03-shared-engine.md` §Observability). Bulk product additionally exposes `image_mover_bulk_run_progress{migration_id}` (0.0–1.0).
- Structured JSON logs, one line per job state transition; correlation field `migration_id`.
- Per-run **summary artifact** written to S3 at end-of-run: CSV (one row per job) and JSON (aggregate counters + per-account breakdown).

### 6.9 Deployment

There are two artifacts to deploy:

**`image-mover-operator`** (the controller):
- Statically linked Go binary, shipped in either a `scratch` or distroless image. `scratch` is the default; distroless is the fallback if we need `ca-certificates`, `tzdata`, or a debug shell.
- Runs as a single-replica `Deployment` (controller-runtime supports leader election if we ever need HA).
- Pod is associated with an AWS role via **EKS Pod Identity** (IRSA as fallback). That role is granted `sts:AssumeRole` on a list of per-account `image-mover` roles, which hold the ECR push permissions in the destination accounts.
- Helm chart in `deploy/helm/image-mover-operator/`. CRD is installed via the chart.
- Routes ConfigMap and source-credentials Secret are mounted into the pod.

**`image-mover-bulk`** (the CLI):
- Same statically linked Go binary style. Distributed as a downloadable artifact (release on GitHub or platform-internal artifact registry); not deployed to the cluster.
- Operators run it from their laptop, an admin bastion, or a CronJob pod that has `kubectl` and a kubeconfig.
- For scheduled top-ups, the platform team's GitOps repo defines a `CronJob` that runs the CLI image with `apply -f /etc/migration/migration.yaml --watch`.

## 7. Non-functional requirements

| Area | Requirement |
| --- | --- |
| Throughput | Sustain ≥500 MB/s aggregate across workers when source and ECR are both healthy. |
| Resumability | A run interrupted at any point resumes with no duplicate copies and no lost progress. |
| Determinism | Two `plan` invocations on the same source state and config produce identical plan artifacts (modulo timestamps). |
| Auth | No long-lived ECR passwords on disk; only short-lived tokens minted via `ecr:GetAuthorizationToken` against Pod-Identity-derived AWS credentials. |
| Security | All source/destination secrets come from Kubernetes Secrets; no flag accepts a plaintext password. |
| Compatibility | Works against the [Distribution](https://github.com/distribution/distribution) registry v2.8+. |
| Reliability | A single transient failure on one image must never abort the whole run. |

## 8. Success metrics

- **Cutover completion:** ≥99% of in-scope (post-filter) images successfully migrated within the planned window.
- **Idempotency:** Re-running the same `migration_id` after completion does zero copies (only HEAD requests).
- **Operator effort:** A platform engineer can produce a plan, review it, and start an apply in under 30 minutes given a populated `migration.yaml`.
- **MTTR for failed images:** Re-running just the failed subset takes <10 minutes of operator setup.

## 9. Open questions

1. **Last-pull-time signal source** — *decided: Distribution access logs.* The `/metrics` endpoint exposes only HTTP-level counters (`registry_http_requests_total{handler, method, code}`) — no per-image or per-tag last-pull timestamps. The planner reads structured Distribution access logs (shipped to CloudWatch Logs or S3 by the registry's existing log pipeline), parses pull events, and computes `last_pull_at` per `(repo, digest)`. Action items: confirm the log destination and format with the registry owner; document the parser's path filtering. If the access log pipeline is unavailable for a given environment, `minLastPullDays` degrades to a warning and admits all images.
2. **Plan artifact storage in S3** — used for two artifacts the operator and auditors need outside the cluster:
   - The **dry-run plan** (CSV + JSON) produced by `image-mover-bulk plan`, so the operator can review and diff before running `apply`.
   - The **end-of-run summary** (CSV + JSON) produced after `apply` completes, used for audit and for handing the "what got migrated" list to other teams.
   These don't fit in DynamoDB (DynamoDB holds per-job state for resumability), and they need to be downloadable by humans without cluster access. S3 is the natural fit. Naming/permissions need to be agreed with the platform team; default is a per-run prefix in a platform-owned bucket. If S3 is too heavyweight, an alternative is writing the artifact as a Kubernetes `ConfigMap` or to a PVC and copying out — but that's clumsier for >1k-row plans.
3. **State backend at scale** — DynamoDB is the proposed default. If predicted item count exceeds ~5M, consider switching to RDS Postgres. Decision deferred until we have a real catalog count.
4. **Helm vs. Kustomize** — both are in use on the cluster; default to Helm unless the platform team prefers otherwise.

## 10. Milestones

The bulk product ships as two artifacts (operator + CLI) plus the shared engine library. Engine work is interleaved with controller work because the controller is the engine's first real consumer. Tests use plain `testing` + `testify` throughout; the controller is exercised against a real apiserver via `envtest`, driven from `TestMain` in plain Go (no Ginkgo/Gomega).

| Milestone | Scope |
| --- | --- |
| M0 — Kubebuilder scaffold + CRD + engine skeleton (1 wk) | `kubebuilder init` + `create api` for `MigrationRun` (`imagemover.example.com/v1alpha1`); replace generated Ginkgo tests with `testing` + `testify`; stand up `envtest` harness driven from `TestMain`. In parallel: `pkg/mover` layout, source catalog client, single-image crane copy in a unit test. |
| M1 — Engine plan mode + controller plan phase (1 wk) | Filters, routing, plan artifact (CSV + JSON to S3) in the engine. Reconciler implements `Pending → Planning` and writes `status.totals.planned`. `image-mover-bulk plan -f migration.yaml` emits the artifact without submitting a CR. |
| M2 — Controller apply with in-memory engine state (1 wk) | Reconciler dispatches plan entries to a bounded worker pool, runs crane copies via the engine, updates `status.totals` periodically, emits Kubernetes events on phase transitions. ECR keychain wired via Pod Identity + per-account `sts:AssumeRole`. `image-mover-bulk apply -f migration.yaml [--watch]` submits a CR and follows status. Smoke run: 50 repos to a single dest account. |
| M3 — DynamoDB state + resumability (1 wk) | Engine state backend on DynamoDB with deterministic `Job.ID`. Verify that killing the controller pod mid-run resumes correctly on the next reconcile (no duplicate copies, no lost progress). Idempotency check via destination manifest HEAD. Referrer discovery + copy (Referrers API with cosign tag-scheme fallback). |
| M4 — Observability + failure-class handling (1 wk) | Prometheus metrics from the engine + bulk-specific `image_mover_bulk_run_progress`; structured JSON logs with `migration_id` correlation; per-account ECR throttling backoff + `image_mover_throttle_total` metric; summary artifact written to S3 on terminal phase; `image-mover-bulk status` and `report` subcommands. |
| M5 — Helm chart + multi-account smoke test (1 wk) | Helm chart at `deploy/helm/image-mover-operator/` (CRD installed by chart, single-replica `Deployment`, Pod Identity association, mounted routes ConfigMap + source-creds Secret). Full multi-account smoke run against staging exercising at least three destination accounts. Operator pause control (`spec.pause: true`). |
| M6 — Hardening + production cutover (1 wk) | Operator runbook (including ECR-quota partitioning between operator and self-service); scheduled top-up `CronJob` example in the platform GitOps repo; decommission criteria for the source registry; security review of the per-account `image-mover` IAM roles. |

## 11. Architecture rationale

The admin invocation model is a CLI client of a Kubebuilder controller, *not* a self-contained Job. This was chosen over the alternatives because:

- A 10 TB cutover takes days; binding it to a CLI process on someone's laptop is fragile. The controller owns long-running work.
- `kubectl get migrationruns` is a durable, RBAC-protected status surface available to anyone who can reach the cluster — better than parsing pod logs.
- Kubebuilder is the upstream sigs.k8s.io project and is the platform team's existing standard. operator-sdk would also work but adds no value here.

### Why self-service does not also submit `MigrationRun` CRs

Self-service requires the user's IAM identity to reach ECR (so IAM policy enforces against the user, and CloudTrail records the user's session name). The controller reconciles CRs with its *own* AWS identity, which would defeat that. Therefore self-service runs the shared engine library in-process using `AssumeRoleWithWebIdentity`-derived credentials, and the controller path is bulk-only. Cross-product idempotency is preserved because both products write to the same DynamoDB state table with the same deterministic `Job.ID` formula.
