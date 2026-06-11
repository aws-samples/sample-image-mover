# PRD: Scale-out execution via Kubernetes Jobs

> **Status:** Draft. Implementation gated on a baseline measurement of the
> single-pod model (see §9). Targets the bulk migration product
> (`docs/01-prd-bulk-migration.md`); self-service scale-out is out of scope.

## 1. Summary

Today every `MigrationRun` runs end-to-end inside a single operator pod
using a bounded goroutine worker pool. That works fine for runs up to
roughly five thousand images. Past that point **the binding constraint
is network bandwidth, not CPU or memory** — the operator pod is
limited by its node's NIC, and there is no useful way to scale a
single pod past that ceiling.

The numbers make this clear. On a typical EKS data plane, a single
worker node's NIC is 5–25 Gbps depending on instance type, with
practical sustained image-copy throughput in the 1–3 Gbps range
after TLS overhead, registry rate limits, and the operator's
own copy/push handshake. For 50,000 images at realistic compressed
sizes:

| Avg compressed size | Total bytes | Time at 2 Gbps |
| --- | --- | --- |
| 50 MiB | ~2.5 TiB | ~3 hours |
| 200 MiB | ~10 TiB | ~12 hours |
| 500 MiB | ~25 TiB | ~30 hours |

The 500 MiB row is multi-day, blocking on one pod's NIC. CPU and
memory have plenty of headroom in every case we've measured —
adding more goroutines to one pod does nothing because the NIC
saturates before the goroutine pool does.

This PRD describes splitting the operator's responsibilities so that
**the reconciler stays in one pod** but **per-image copy work is
dispatched to N parallel worker pods** managed by a Kubernetes
`batch/v1` Job. Workers pull their assignments from DynamoDB using a
work-stealing protocol; the reconciler aggregates per-image state from
the same store and watches the K8s Job for completion. Workers are
the same binary as the operator, run with a `--mode=worker` flag.

**Worker count = node count.** Two worker pods on the same node
share that node's NIC, so co-located pods give zero scale-out.
Pod anti-affinity on `kubernetes.io/hostname` is a hard requirement,
not an optimization (§6.10).

The change is invisible to operators submitting a `MigrationRun` —
existing CRs migrate without spec changes. The change is highly visible
to the platform's compute footprint, since a 50,000-image migration may
spawn 100+ pods across **distinct nodes** for the duration of the run.

## 2. Goals

| # | Goal |
| --- | --- |
| G1 | Make a 50,000-image migration finish in well under a working day with realistic per-image sizes (5–500 MiB compressed). The path is aggregate bandwidth — N workers on N distinct nodes, each saturating its own NIC. |
| G2 | Preserve every safety property of the current model: deterministic Job.ID, DynamoDB-backed resumability, idempotent re-run, signature/SBOM/attestation propagation, summary artifact upload, ECR multi-account routing. |
| G3 | Keep the user-facing surface unchanged. Operators submit the same `MigrationRun` CR; `kubectl get migrationrun` shows the same status; pause/resume works the same way. |
| G4 | Bound per-MigrationRun K8s object footprint. A migration of any image count creates at most a handful of new K8s objects (Job + 2 ConfigMaps), regardless of how many images participate. |
| G5 | Keep the codebase honest about its boundaries. The shared engine library (`pkg/mover/`) stays Kubernetes-free; orchestration logic lives in `internal/controller/`. |

## 3. Non-goals

| # | Non-goal | Why excluded |
| --- | --- | --- |
| NG1 | Auto-tuning worker count based on observed throughput. | Operators set `spec.concurrency.workers` explicitly. Closed-loop tuning is a follow-up if static tuning proves inadequate. |
| NG2 | Custom worker pod placement (specific nodes, dedicated nodepools, taints/tolerations beyond defaults). | Out of scope; defer to standard chart values overrides. |
| NG3 | Cross-cluster scale-out — workers running in a different K8s cluster from the reconciler. | One cluster's K8s Job machinery is plenty. Cross-cluster adds a control-plane sync problem we don't need to solve. |
| NG4 | Replacing the in-cluster reconciler with a Lambda / Step Function / external orchestrator. | The CR is the user-facing surface; an in-cluster reconciler is the right fit for that. |
| NG5 | Scale-out for the self-service product. | Self-service runs in-process inside its API server because it requires the user's IAM identity (`AssumeRoleWithWebIdentity`); a multi-pod scale-out for self-service is a separate design with different auth constraints. |

## 4. Users and primary use cases

The scale-out design changes who runs what, but does not change who
*submits* migrations. The same operator personas from PRD §4 continue
to use the system the same way.

What changes is the **platform team's** view of the system: they need
to provision (or be ready for) headroom in the cluster for a
parallelism-N pod burst during cutover, and their observability stack
needs to handle a per-pod metrics scrape rather than one operator-pod
scrape.

## 5. User stories

- *As a platform engineer*, I can submit a `MigrationRun` covering 50,000 images and finish it in two hours rather than a day.
- *As a platform engineer*, I can `kubectl describe migrationrun <name>` and see the same status fields I see today; I don't need to learn a new resource type or query workers individually.
- *As a platform engineer*, I can pause a 50,000-image run mid-flight and the worker pods drain cleanly without losing progress.
- *As a cluster admin*, I see a single `batch/v1` Job per active MigrationRun, not 50,000 individual Jobs. Etcd's object count stays bounded.
- *As a security/compliance reviewer*, I can audit a finished run via the same S3 summary artifact whether the operator ran in single-pod or scale-out mode — the artifact format does not change.

## 6. Functional requirements

### 6.1 Component split

The single operator binary continues to ship as one container image.
A `--mode` flag selects behavior:

- `--mode=operator` (default): runs the reconciler. Watches `MigrationRun`,
  plans, creates K8s Jobs, polls DDB for status, builds summary artifacts.
- `--mode=worker`: runs the per-image copy loop. Reads its run's
  config from a mounted ConfigMap, claims jobs from DDB, copies, exits.

The shared engine code (`pkg/mover/`) is consumed by both modes
unchanged. Operator mode keeps the reconciler + planner; worker mode
calls a new `pkg/mover/run.RunOne(ctx, mover.Job)` extracted from the
existing `Engine.runJob` (see §6.5).

### 6.2 Reconciler responsibilities (lightweight orchestrator)

The reconciler is the **user-facing surface** and the **lifecycle
orchestrator**. It does not copy bytes.

Per-phase behavior:

1. **`Pending → Planning`**: Run the planner. For every `mover.Job`
   the planner produces, write a row to DynamoDB with `status: Queued`,
   `claimed_by: ""`. Persist `status.totals.planned`.
2. **`Planning → Running`**: Create one `batch/v1` Job in the operator's
   namespace with:
   - `spec.parallelism = spec.concurrency.workers` (default 32)
   - `spec.completions = totals.planned`
   - `spec.completionMode = Indexed` (workers don't need the index, but it
     gives K8s Job machinery cleaner tracking)
   - `spec.backoffLimit = 0` per individual pod; pod failures don't
     auto-restart, the work-stealing protocol re-claims after lease
     expiry instead.
   - `spec.ttlSecondsAfterFinished = 3600`
   - Pod template runs the operator image with `--mode=worker` and
     mounts the two run ConfigMaps + the source-creds Secret.
3. **`Running` poll**: On each Reconcile (`RequeueAfter: 5s`), read
   per-image totals via `state.Store.GetMany(planJobIDs)` and update
   `status.totals.{succeeded, skipped, failed, inProgress}`. Watch the
   K8s Job for terminal state.
4. **Terminal**: When `succeeded + skipped + failed == planned` AND
   the K8s Job is no longer running, set `phase = Succeeded` if
   `failed == 0` else `Failed`. Build the summary artifact, upload it,
   set `summaryArtifactURL`, set `completedAt`, mark conditions, and
   delete the Job (or rely on the TTL).

Two sources of truth, by design:

| Source | Truth about |
| --- | --- |
| DynamoDB | Per-image state (which jobs succeeded/failed/skipped/in-progress) |
| K8s Job status | Workers-running state (how many pods active, parallelism, terminal) |

The reconciler watches both. They can disagree transiently — a worker
pod that OOM-kills mid-copy leaves DDB rows in `claimed` state until
the lease expires; the K8s Job tallies a pod failure. Reconciler
treats DDB as authoritative for `totals`, K8s Job as authoritative for
"are workers still running?"

### 6.3 Worker responsibilities

A worker pod runs in a tight loop:

1. **Bootstrap.** Read `MIGRATION_ID` env var, find the run's config
   ConfigMap, parse it. Build the source `authn.Authenticator` from the
   mounted source-creds Secret. Build the destination keychain via Pod
   Identity → AssumeRole (same code path as today's operator).
2. **Claim.** Find an unclaimed (or lease-expired) job in DDB for this
   `migration_id`. Conditional-update to claim it.
3. **Copy.** Call `pkg/mover/run.RunOne(ctx, claimedJob)` — runs the
   same per-job code path the operator runs today (idempotency HEAD
   check, copy with retry, referrer discovery + copy, write
   `JobResult` back to DDB).
4. **Loop.** Go to step 2 until no claimable jobs remain.
5. **Exit 0** when the queue is empty.

Worker pods do not write Kubernetes events or interact with the
`MigrationRun` CR. All progress is recorded in DDB; the reconciler
aggregates.

If a worker pod dies mid-copy, its claim has a 5-minute TTL.
Another worker reclaims the row after that elapses. The deterministic
`Job.ID` ensures the second worker's HEAD-on-destination idempotency
check correctly skips any layers the first worker already pushed.

### 6.4 K8s object footprint

For a MigrationRun of any image count, the operator creates exactly:

| Object | Count | Lifetime |
| --- | --- | --- |
| `batch/v1` Job | 1 | Ends at terminal phase, TTL'd |
| ConfigMap (run config) | 1 | Lives with the MigrationRun |
| ConfigMap (routes copy) | 1 | Lives with the MigrationRun |
| ServiceAccount | 0 (reuses operator's) | — |
| Pod | up to `parallelism` at any moment | Self-terminating |

DynamoDB rows scale linearly with image count, but DDB is built for
millions of rows; this is fine.

A 50,000-image migration creates **3 K8s objects + N pods**. Etcd is
unaffected by the image count.

### 6.5 Engine refactor

`pkg/mover/run/run.go` exposes a new function:

```go
// RunOne executes a single Job end-to-end (idempotency check, copy,
// referrer discovery + copy, retry on transient errors). Persists the
// resulting JobResult to the supplied state.Store. Used by both the
// operator's in-process worker pool (today) and the standalone worker
// binary (scale-out mode).
func RunOne(ctx context.Context, job mover.Job, deps RunOneDeps) (mover.JobResult, error)
```

`RunOneDeps` carries the same dependencies the engine takes today:
`Copier`, `Discoverer`, `Store`, `Metrics`, `Logger`, retry policy.

The existing `Engine.Run([]Job)` becomes a thin wrapper that calls
`RunOne` from a goroutine pool — preserving today's single-pod path
unchanged. The worker binary calls `RunOne` directly in its
claim-and-copy loop.

This refactor is the smallest change that supports both execution
models. Tests for `RunOne` are essentially the existing engine tests
re-targeted at one job at a time.

### 6.6 Work-stealing protocol

Workers claim jobs from DynamoDB using conditional writes. The state
table gains two fields per row:

| Field | Type | Purpose |
| --- | --- | --- |
| `claimed_by` | String | Worker pod name. Empty when unclaimed. |
| `claimed_at` | Number (epoch s) | When the current claim was made. Used with `claim_ttl` to expire dead workers. |

The claim operation:

```
UpdateItem(
  Key: { id: <JobID> },
  ConditionExpression:
    "(attribute_not_exists(claimed_by) OR claimed_by = :empty)
     OR (claimed_at < :lease_cutoff)",
  UpdateExpression:
    "SET claimed_by = :worker, claimed_at = :now, status = :inprogress",
  ExpressionAttributeValues: {
    ":worker": <pod_name>,
    ":now": <epoch_now>,
    ":empty": "",
    ":inprogress": "InProgress",
    ":lease_cutoff": <epoch_now - 300>     // 5-minute lease
  }
)
```

If the `ConditionExpression` fails, another worker holds the claim;
the worker tries the next row.

To avoid every worker scanning the whole table on every claim attempt,
workers paginate through the planned job IDs and scan opportunistically.
The exact discovery query is an open question (§9.2).

The `state.Store` interface gains one method:

```go
Claim(ctx context.Context, id string, workerID string, leaseSeconds int) (claimed bool, err error)
```

In-memory Memory implementation: trivial (mutex + check). DynamoDB
implementation: the conditional UpdateItem above.

### 6.7 Pause / resume

Pause works the same way users see it today, with one behavioral change:

- **Pause** sets `phase = Paused`. The reconciler **deletes the K8s
  Job** (not the MigrationRun, not DDB rows). Worker pods receive
  `SIGTERM`. They handle it by aborting any in-flight `crane` HTTP
  request and exiting; their current claim ages out via lease TTL.
  In-flight DDB writes for already-completed jobs land before exit so
  no progress is lost.
- **Resume** transitions back to `Pending`. The reconciler re-plans,
  upserts any new DDB rows, creates a new K8s Job. The work-stealing
  loop in workers naturally skips already-`Succeeded` jobs via the
  same `checkResumable` logic the engine uses today.

Net cost of pause/resume: TTL window (5 minutes) of dead claims, plus
the time to re-plan and re-create the Job. Same shape as today.

### 6.8 Failure handling

Three failure modes worth distinguishing:

| Failure | Detection | Recovery |
| --- | --- | --- |
| Single image's copy fails after retries | Worker writes `status: Failed` to DDB | DDB row is terminal; reconciler counts it in `totals.failed`. No re-attempt. |
| Worker pod dies mid-copy | Claim lease expires after 5 min | Another worker reclaims, retries from scratch (idempotent HEAD check skips already-pushed layers) |
| K8s Job pod scheduling failure | K8s `.status.failed` increments without DDB rows changing | Reconciler watches K8s Job; if `failed == parallelism` and no progress in DDB for >10 min, mark MigrationRun `Failed`. |

The third case is new — under today's single-pod model, scheduling
failure means the operator pod itself never came up. Now it means a
percentage of worker pods can't schedule. We need a mechanism to
distinguish "transient pod scheduling pressure" from "fatally broken
pod template" — see §9.3.

### 6.9 Backwards compatibility

The scale-out model is gated by a chart-level config:

```yaml
controller:
  executionMode: scaleout    # in-pod | scaleout
```

Default is `in-pod` (today's behavior) for the v1 release of scale-out.
Operators flip to `scaleout` per their cluster's readiness. Both modes
can coexist in different clusters from the same chart version.

In-flight migrations under one mode cannot transparently switch to the
other; operators need to drain to a quiet state before flipping.

### 6.10 Pod anti-affinity (one worker per node)

The K8s Job's pod template includes hard pod anti-affinity on
`kubernetes.io/hostname`:

```yaml
spec:
  template:
    spec:
      affinity:
        podAntiAffinity:
          requiredDuringSchedulingIgnoredDuringExecution:
            - labelSelector:
                matchLabels:
                  app.kubernetes.io/name: image-mover-worker
                  app.kubernetes.io/migration-id: <migration_id>
              topologyKey: kubernetes.io/hostname
```

This is **not an optimization**. Two worker pods on the same node
share that node's NIC; co-located pods give zero bandwidth
scale-out. Without anti-affinity, `parallelism: 50` on a 5-node
cluster could schedule 10 pods per node and migrate at the same
speed as `parallelism: 5`.

The label scope (`migration-id`) is intentional: anti-affinity
applies *within* a single MigrationRun, not across the cluster. Two
MigrationRuns running concurrently can co-locate one pod each on
the same node — they share NIC anyway since they're going to/from
the same registries, and forcing different nodes for unrelated runs
would waste capacity.

**Implication for cluster sizing.** If the cluster has fewer nodes
than `spec.concurrency.workers`, excess pods stay `Pending`. The
reconciler should detect this (§9.3) and either degrade gracefully
or surface a clear "cluster has N usable nodes; raise capacity or
lower workers" message in the CR's status.

Source-side bandwidth is still the global ceiling — see §11.4 for
the `storage.s3.redirect` requirement on the source Distribution
registry. With redirect enabled, S3 serves the layer bytes directly
and per-node NIC scaling is meaningful. Without it, every byte
flows through one Distribution pod and the dashboard's per-node
worker count caps out at "however many one Distribution pod can
serve."

### 6.11 Dashboard impact

The dashboard (PRD `docs/06-prd-dashboard.md`) is read-only over
the same K8s + Prometheus surface, so most of it works unchanged.
A short list of what stays correct, what breaks subtly, and what
needs explicit updates:

**Works unchanged**

- **Runs list page.** Phase pills and totals come from
  `MigrationRun.status`, which the reconciler still owns. The CR
  shape doesn't change with scale-out.
- **Pause/unpause toggle.** Sets `spec.pause`; the reconciler
  cancels the K8s Job. UI flow is identical.
- **S3 console deep-link.** Operator still uploads the summary
  artifact on terminal phase.
- **Conditions block, spec summary, referrers panel.** All come
  from the CR or operator-wide Prometheus aggregates that don't
  change shape.

**Breaks subtly**

- **Per-row throughput in the runs table.** The current
  implementation runs `sum(rate(image_mover_jobs_total[2m]))` and
  surfaces the operator-wide aggregate as a per-run fallback when
  the `migration_id` label isn't present. Under scale-out, the
  `image_mover_jobs_total` metric is now emitted by **N worker
  pods** rather than one operator pod. The PromQL `sum(...)`
  already handles the multi-pod aggregation correctly — but the
  per-pod scrape cardinality grows from 1 to N. With Prometheus's
  default `scrape_interval: 1m`, sample count per query stays
  roughly the same, but storage grows ~N×.
- **`/api/permissions` self-check.** No change — the dashboard SA
  still talks to the K8s API for `migrationruns`, not workers.
- **Per-account table.** The dashboard's queries already use
  `sum by (dest_account) (...)` which collapses across all
  reporting pods. Under scale-out, the same query continues to
  work; it just sums across more series.

**Needs explicit changes (small)**

- **Active runs tile sparklines.** Currently
  `sum(rate(image_mover_jobs_total[2m]))`, intended as "this run's
  recent throughput" but rendering operator-wide aggregate. Under
  scale-out the same query produces the same visual; the v2
  per-`migration_id`-label fix unblocks proper per-run rendering
  whether scale-out is enabled or not. **No work specific to
  scale-out.**
- **Backend's K8s watch.** The dashboard backend's `runWatchLoop`
  polls `MigrationRunList` every 5s. Scale-out doesn't change the
  CR count, so the watch is unaffected. **No change.**
- **The misinstall banner.** Checks RBAC for `migrationruns` and
  `configmaps`. Scale-out adds a `Job`/`Pod` resource axis the
  dashboard does **not** read in v1, so the banner stays accurate.
  **No change.**

**Worth adding for scale-out (v2 dashboard work, not v1)**

- **Worker fleet panel.** Show the per-MigrationRun K8s Job
  status: `parallelism / completions` from `Job.status`, plus a
  per-pod table (pod name, node, phase, last claim time from DDB).
  This is the analog of "active worker nodes" the analytics page's
  mock had — except now it's *real* per-cluster compute, not a
  goroutine count fiction. Estimated work: one new panel on the
  run detail page, ~2 days.
- **Bandwidth saturation indicator.** Per-account bytes-pushed
  rate vs. per-node NIC capacity from `kubelet`'s
  `node_network_transmit_bytes_total`. Tells operators whether
  they're getting the scale-out they paid for or whether something
  upstream is bottlenecking. Estimated work: one chart, two
  PromQL queries, ~half a day. Requires `node-exporter` or
  equivalent in the cluster.
- **Live per-job feed.** The reason this was a v2 ask in the
  dashboard PRD (operator hadn't published per-job state outside
  DDB). Under scale-out, **N pods write per-job logs**; the
  dashboard would have to either tail N pods' logs or grow a DDB
  read path. The DDB option becomes more attractive under
  scale-out because the dashboard is already going to want a
  per-pod view, and DDB-backed reads sidestep "which pod's logs?"
  entirely.

The dashboard's v1 design (read-only over K8s API + Prometheus)
holds up well under scale-out. **No v1 dashboard changes are
required to ship scale-out**; the work above is additive
enhancement.

## 7. Non-functional requirements

| Area | Requirement |
| --- | --- |
| Throughput | At parallelism = 100 with default 4 vCPU / 8 GiB worker pods, sustain ≥1,000 images/minute for typical-shape images (50 MiB compressed). |
| Resumability | A run interrupted at any point — controller pod restart, worker pod death, K8s Job deletion — resumes with no duplicate copies and no lost progress. Same property as today. |
| Determinism | Two `plan` invocations on the same source state and config produce identical plan artifacts (modulo timestamps). Same property as today. |
| K8s footprint | At most 3 K8s objects + N pods per MigrationRun, where N ≤ `spec.concurrency.workers`. |
| Observability | Per-pod metrics scrape via Prometheus discovery. Per-pod logs via existing log pipeline. Same metric and log shape as today; the `migration_id` label remains the correlation key. |
| Auth | Workers reuse the operator's Pod Identity association — same role, same trust policy. No new IAM resources required. |
| Security | Workers' ServiceAccount has only the permissions the operator's already does (read source-creds Secret in the operator namespace, no other Secrets). |

## 8. Success metrics

- **Cutover throughput**: 50,000-image staging migration completes in
  ≤ 2 hours wall clock with parallelism = 100.
- **K8s impact**: Etcd object count delta during a 50,000-image run is
  ≤ 10 (one Job, two ConfigMaps, ≤ N transient pods that don't persist
  in etcd post-completion).
- **Resumability**: A staged 10,000-image migration interrupted by
  `kubectl delete job` mid-run resumes via re-creating the Job and
  finishes with `succeeded == planned`.
- **No double-copies**: For every image in any test run, ECR
  `imagePushedAt` shows exactly one push timestamp per `(repo, tag)`,
  even when worker pods are forcibly killed.

## 9. Open questions

### 9.1 How do workers discover claimable jobs efficiently?

A naive `Scan` of the state table per claim attempt is O(table size)
per worker per claim — fine for thousands of rows, awful at hundreds
of thousands. Two candidates:

- **GSI on `(migration_id, status)`**: query the index for `status = Queued`
  with a small page size. Cheap reads, but adds an index to the table
  which costs write capacity.
- **Per-MigrationRun "manifest" item**: the reconciler writes a list
  of all planned `Job.ID` values into a single DDB item (or chunked
  items if it exceeds the 400 KB limit). Workers read this once at
  startup and iterate locally. Simpler schema, more reads when planned
  count is large.

Pick before implementation. Likely the GSI for runs > 100k images, the
manifest item for smaller. The state.Store interface should support
both implementations behind a query method without exposing DDB
internals.

### 9.2 How does the reconciler decide a run is *truly* done?

Two terminal signals — `succeeded + skipped + failed == planned` from
DDB, and the K8s Job's `.status.{succeeded, failed} == .spec.completions`.
They should agree, but during the brief window where a worker has
written its last DDB row but not yet exited, they may disagree. The
reconciler should require **both** to be terminal before declaring the
run done, with a fallback timeout (~10 minutes) if K8s Job stays
running with no DDB progress (suggests a hung worker — kill the Job
and force terminal phase).

### 9.3 How do we distinguish transient pod scheduling failures from broken pod templates?

A scale-out run that submits a Job with `parallelism: 100` to a small
cluster might see only 20 pods schedule. The other 80 sit `Pending`.
This is normal — K8s scheduler will get to them. But a Job submitted
with a fatally broken template (bad image, missing volume) sees pod
after pod fail to start, K8s Job's `.status.failed` climbs, and we
shouldn't keep retrying.

The reconciler needs a heuristic: if the K8s Job has been running for
> N minutes with `succeeded + failed == 0`, mark the MigrationRun
`Failed` and surface the pod's reason in `status.conditions`. N is an
open question — 5 minutes? 10? Configurable via chart values?

### 9.4 Pod-side observability

Per-pod metrics scrape works automatically with `prometheus-operator`
via PodMonitor. But each worker pod's lifetime might be 30 seconds —
shorter than Prometheus's default 30-second scrape interval. We need
either (a) push-based metrics (Prometheus Pushgateway), or (b) accept
that short-lived workers' metrics are lossy and rely on DDB rows for
post-hoc analysis.

Recommendation: **(b)**. The summary artifact in S3 is the audit
trail; per-pod metrics are operational nice-to-haves. If real-time
throughput visibility matters, increase per-worker job count via a
`spec.concurrency.workersPerPod` knob (workers process M images
sequentially before exit, amortizing startup) — out of scope for v1
but called out here.

### 9.5 ECR rate limits

Today's single-pod model has the operator pod as the natural
chokepoint for ECR API calls. Scale-out removes that. 100 worker pods
all calling `ecr:GetAuthorizationToken`, `BatchCheckLayerAvailability`,
and `InitiateLayerUpload` simultaneously will trip ECR's account-level
quotas faster.

Mitigation: workers share the same `image_mover_throttle_total` metric;
the engine's existing exponential-backoff retry kicks in. **The
already-deferred PRD §6.1 rate limiters become more important** under
scale-out — not gating, but the cost of skipping them is higher. Worth
implementing alongside scale-out.

### 9.6 Bandwidth baseline before milestone S1

We've claimed a per-node ceiling of ~2.5 Gbps practical sustained
throughput (§11.4). That number is industry rule-of-thumb; the real
number depends on instance type, source registry latency, and ECR
region affinity. **Before committing to S1**, run a controlled
bandwidth measurement:

1. One worker pod on an m5.xlarge (or whatever the cluster's
   default worker instance type is).
2. 1,000-image migration with 50 MiB synthetic images (so the
   work is bytes-bound, not request-bound).
3. Observe `node_network_transmit_bytes_total` on the worker node
   for the duration. Compute the saturated throughput as
   95th-percentile minute-rate.
4. Result decides cluster sizing for the production cutover and
   sets the success-metric threshold for §8.

If saturation is lower than ~2 Gbps, dig in before scale-out work
starts — there may be a per-pod CPU ceiling we haven't hit
because we've never had a sustained-bandwidth workload to expose
it. Fix the per-pod ceiling first; horizontal scaling on a
slow-per-node baseline just multiplies the slowness.

### 9.7 Distribution S3 redirect mode

Source registry config (`storage.s3.redirect`) is a runbook
prerequisite (§11.4). The S0/S1 measurement above implicitly
assumes redirect=true. If the cluster's existing Distribution
install has redirect=false and migrating to true is operationally
expensive (e.g. it's also a pull-through cache), the scale-out
ceiling is "Distribution's NIC", and the design doesn't deliver
its goals. Confirm before S1.

## 10. Milestones

| Milestone | Scope |
| --- | --- |
| S0 — Baseline measurement (1 wk) | Run a controlled 5,000-image migration on the current single-pod model with `workers: 128`, 4 vCPU / 8 GiB pod. **Specifically measure node-level NIC saturation** via `node_network_transmit_bytes_total` (§9.6) — the per-pod CPU/memory ceiling we used to assume was the bottleneck is almost certainly *not*. Also: wall clock, p95 per-image time, ECR throttle rate, peak operator memory, and confirm the source Distribution has `storage.s3.redirect: true` (§9.7). Use the result to decide whether scale-out is justified and to size the production cluster. **Implementation gated on this measurement.** |
| S1 — Engine refactor (1 wk) | Extract `RunOne` from `Engine.runJob`. `Engine.Run([]Job)` becomes a wrapper. All existing tests pass; one new test for `RunOne` per scenario. |
| S2 — Worker binary (1 wk) | New `--mode=worker` path in `cmd/main.go`. `state.Store.Claim` method (memory + DDB impls). Worker's claim-loop logic in `cmd/worker_loop.go`. End-to-end test using two in-cluster workers against an in-memory Distribution. |
| S3 — Reconciler scale-out path (1 wk) | New `EngineRunner` variant that creates `batch/v1` Job + 2 ConfigMaps instead of starting a goroutine. K8s Job watch + DDB poll for status. Smoke test on EKS Auto Mode with `parallelism: 10`. |
| S4 — Helm chart + executionMode toggle (0.5 wk) | Chart values gain `controller.executionMode`. Worker pod template (with image, RBAC, env). Documentation. |
| S5 — Production-scale validation (1 wk) | 50,000-image staging migration with `parallelism: 100`. Verify §8 success metrics. Tune worker resource requests/limits based on observed CPU/memory. |
| S6 — Hardening + cutover (1 wk) | Fault-injection tests (kill workers mid-run, K8s Job deletion mid-run). Documentation update for operator runbook. Default `executionMode` flips from `in-pod` to `scaleout` in the chart. |

## 11. Architecture rationale

The design hinges on three load-bearing decisions:

### 11.1 Why one K8s Job, not many

The alternative — one `batch/v1` Job per `mover.Job` — sounds simpler
but doesn't scale. Etcd recommends ≤ 5,000 active Jobs per namespace,
and a 50,000-image migration would blow through that fivefold. One
Job with `parallelism: K, completions: N` is the standard K8s shape
for "do N units of work, K at a time." It's the right primitive.

### 11.2 Why work-stealing, not pre-assignment

Workers could be pre-assigned slices of the plan via `spec.completionMode = Indexed`
(each pod gets a unique index from 0 to N-1, maps the index to its slice).
That avoids the conditional-write claim protocol entirely.

But pre-assignment fails badly on heterogeneous workloads — if pod 17's
slice happens to contain three 5 GB images while pod 23's slice is all
1 MB images, pod 23 finishes in seconds and sits idle while pod 17
takes an hour. Work-stealing makes every worker draw from the same
queue, so the run finishes when the longest-running individual job
finishes, not when the worst-case slice finishes.

### 11.3 Why the reconciler stays as a coordinator

The two alternatives we considered:

- **Reconciler stays heavy** — implements its own retry queue above
  K8s Job's `backoffLimit`. Rejected: duplicates K8s Job semantics with
  no upside.
- **Reconciler disappears** — workers self-orchestrate, K8s Job
  completion is the sole "is this done" signal. Rejected: the CR is
  the user-facing surface and `kubectl get migrationrun` showing live
  status is part of the product, not an implementation detail.

The Option 1 model — reconciler-as-coordinator — fits the existing
codebase shape (the reconciler in `internal/controller/` keeps its
phase machine; the engine in `pkg/mover/` stays Kubernetes-free) and
keeps the user surface unchanged. It is the smallest-blast-radius
change that gets us horizontal scale.

### 11.4 Why N nodes, not N pods (and why Distribution S3 redirect matters)

This is the design's central constraint. The single-pod throughput
ceiling is the worker node's NIC, not its CPU. Two corollaries
follow:

**Two pods on the same node = one pod's bandwidth.** Kubernetes
doesn't shape per-pod bandwidth by default; the kernel queues all
pod traffic through the node's single NIC. So `parallelism: 50`
without anti-affinity, scheduled onto 5 nodes, gets you 5× the
throughput of `parallelism: 1` — not 50×. §6.10 makes this a hard
schedulability constraint via `requiredDuringScheduling`.

**Source-side bandwidth is the global ceiling.** Two distinct
configurations of Distribution exist:

| Mode | Layer-byte path | Source-side ceiling |
| --- | --- | --- |
| `storage.s3.redirect: true` (recommended) | Worker → S3 directly (Distribution returns a 302) | S3's per-bucket throughput, very high |
| `storage.s3.redirect: false` (default) | Worker → Distribution pod → S3 | Distribution pod's NIC, ~3 Gbps |

If the cutover's source Distribution isn't configured with
redirect, scale-out plateaus at ~3 Gbps no matter how many worker
pods you provision — every byte funnels through one source pod's
NIC. **Confirming `redirect: true` is a runbook prerequisite for
any cutover above ~5,000 images.** The smoke harness's distribution
chart (`deploy/helm/distribution/`) should default to redirect mode
or explicitly call out the trade-off.

**Cluster sizing math.** For a 50,000-image cutover at 200 MiB
average compressed size (~10 TiB total) with a 4-hour wall-clock
target:

- Required aggregate bandwidth: 10 TiB / 4h = ~5.7 Gbps sustained
- Per-node practical ceiling: ~2.5 Gbps after overhead
- Required worker count = node count = ⌈5.7 / 2.5⌉ = 3 nodes
  minimum, 5 for headroom and retry burst capacity

For 50 TiB total at the same wall-clock target: 25 nodes. That's
the kind of footprint operators need to plan for, and it doesn't
appear anywhere in the PRD without this rationale section.

### 11.5 Why the dashboard doesn't need scale-out work to ship v1

Spelled out in §6.11. The short version: the dashboard reads
`MigrationRun.status` and operator-wide Prometheus aggregates, and
both surfaces are unchanged by scale-out. The reconciler still owns
phase, totals, conditions, summary artifact URL. Workers just write
to the same DynamoDB and emit metrics with the same names — the
PromQL `sum(...)` queries collapse multi-pod cardinality
correctly.

Three "nice to have" dashboard additions become more attractive
*because of* scale-out (§6.11 enhancement list), but none of them
are blockers. The dashboard ships v1 against the in-pod model and
v1.x against the scaleout model with **zero** code changes
required.
