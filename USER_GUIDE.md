# User guide

How to configure, submit, monitor, pause, and troubleshoot a `MigrationRun`.

This guide assumes the operator and Distribution charts are already
installed and reachable from your cluster — see the root [`README.md`](README.md)
for the install steps. If you're new to the project, that's the doc to read
first; this one picks up where it leaves off.

For the why-decisions and the runtime model, see [`ARCHITECTURE.md`](ARCHITECTURE.md).
For the formal product requirements, see
[`docs/01-prd-bulk-migration.md`](docs/01-prd-bulk-migration.md).

## Table of contents

- [Concepts](#concepts)
- [Prerequisites](#prerequisites)
- [The two cluster objects you need](#the-two-cluster-objects-you-need)
  - [Source credentials Secret](#source-credentials-secret)
  - [Routes ConfigMap](#routes-configmap)
- [Submitting a migration](#submitting-a-migration)
- [Monitoring a run](#monitoring-a-run)
- [Dashboard (web UI)](#dashboard-web-ui)
- [Rate limiting](#rate-limiting)
- [Tuning worker resources for large images](#tuning-worker-resources-for-large-images)
- [Pausing and resuming](#pausing-and-resuming)
- [Filters](#filters)
- [Multi-account migrations](#multi-account-migrations)
- [Referrers (signatures, SBOMs, attestations)](#referrers-signatures-sboms-attestations)
- [Re-running and idempotency](#re-running-and-idempotency)
- [Common errors](#common-errors)
- [Reference: full MigrationRun spec](#reference-full-migrationrun-spec)

## Concepts

A **migration** moves container images from a source CNCF Distribution
registry to one or more destination Amazon ECR registries. You describe
each migration as a `MigrationRun` Kubernetes resource. The operator does
the work asynchronously and writes progress + results to the CR's status,
plus a CSV+JSON summary artifact in S3.

Three components participate:

1. The **operator pod** runs the controller. One pod handles every CR in
   the cluster. The operator supports two execution modes:
   - **`in-pod`** (chart default): runs the engine in-process inside the
     operator pod. Throughput capped by the pod's NIC.
   - **`scaleout`**: per `MigrationRun` the operator materializes a
     `batch/v1` Job and one **worker pod** per `spec.concurrency.workers`,
     each forced onto a distinct node so each pod gets its own NIC. Set
     `controller.executionMode=scaleout` in the chart to enable.
   The user-facing API is identical between modes — same CR shape, same
   `kubectl get migrationrun`, same pause/resume.
2. The **`MigrationRun` CR** is your declarative input.
3. **AWS** provides ECR (the destination), DynamoDB (durable per-job
   state, plus the work-stealing queue when scaled out), S3 (summary
   artifacts), and IAM roles (Pod Identity and AssumeRole into
   destination accounts). Worker pods reuse the operator's
   ServiceAccount, so the IAM trust topology stays a single tree.

A migration's identity is `spec.migrationId`. That value flows into
DynamoDB row keys, S3 paths, log fields, and metric labels. It must be
unique per logical run.

## Prerequisites

Before submitting your first `MigrationRun`:

| What | Where | How |
| --- | --- | --- |
| Operator running | `image-mover` namespace | `helm install image-mover-operator ...` (root README §1, §6) |
| Source registry reachable | In-cluster Service URL or Ingress | Distribution chart, or your own |
| `source-creds` Secret | Same namespace as the CR | This guide §[Source credentials Secret](#source-credentials-secret) |
| `image-mover-routes` ConfigMap | Same namespace as the CR | This guide §[Routes ConfigMap](#routes-configmap) |
| Per-destination IAM role | Each destination AWS account | Terraform `modules/destination` |
| At least one image in the source | The source registry | Push with `crane copy` or your CI |

## The two cluster objects you need

Every `MigrationRun` references **two existing cluster objects**: a Secret
holding the source registry credentials, and a ConfigMap holding the
routing rules. Neither is created by the operator — you provision them.

### Source credentials Secret

The operator needs read access to the source Distribution registry to
catalog repos, list tags, and pull manifests + layers. It reads the
credentials from a Kubernetes Secret named in `spec.source.authSecretRef`.

Two formats are supported.

**Basic auth** (standard for Distribution with htpasswd):

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: source-creds
  namespace: image-mover
type: Opaque
stringData:
  username: alice
  password: hunter2
```

**Bearer token** (for registries fronted by an OAuth/token service that
issues long-lived tokens; rare in practice for a static-credential
migration but supported):

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: source-creds
  namespace: image-mover
type: Opaque
stringData:
  token: eyJhbGciOiJ...
```

If `username/password` is set, basic auth wins. Otherwise the operator
falls back to `token`. If neither is present, planning fails with a clear
error.

**Generating an htpasswd entry** (when you control the source Distribution
chart's auth):

```sh
htpasswd -Bbn alice hunter2
# alice:$2y$05$...
```

Paste the printed line into the Distribution chart's `auth.htpasswd.entries`
value, helm-upgrade, then create the Secret with the same `username` and
`password` values you fed `htpasswd`. The bcrypt hash is one-way; you
can't recover the password from the chart's Secret.

**Rotation.** When you rotate the source password, update the htpasswd
entry on the Distribution side and the Secret on the operator side in the
same window. Existing in-flight migrations re-fetch the Secret on the next
reconcile, so a brief window of failed `Get`s while the Secret is updated
is normal.

**RBAC.** The operator's ServiceAccount has cluster-wide `get`/`list`/`watch`
on Secrets — which is broad. If your security team requires tighter RBAC,
restrict the chart's `rbac.create` to false, install your own Role +
RoleBinding in the namespace where source Secrets live, and verify the
operator's pod ServiceAccount can still read them.

### Routes ConfigMap

The operator needs to know **where each source image goes**. That mapping
lives in a YAML file inside a ConfigMap. The CR references it via
`spec.routesConfigMapRef`.

The ConfigMap must contain a key named `routes.yaml` (or `routes.yml`, or
`routes`) whose value is the routing rules:

```yaml
# routes.yaml — referenced as ConfigMap data["routes.yaml"]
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

Semantics:

- The `default` block is the fallback. It must set `account` and `region`.
- `rules` are evaluated **top-to-bottom; first match wins**. If no rule
  matches, the default applies.
- `match` is a `path.Match` glob — `*` does NOT cross `/`. So
  `"team-payments/*"` matches `team-payments/api` but **not**
  `team-payments/api/v2`. For nested layouts, write multiple rules.

#### `dest_repo_template` — reshaping the destination repo name

Once a route's `account` and `region` decide *where* an image lands, the
`dest_repo_template` decides *what the destination repository is named
inside ECR*. It's a string substituted by the engine when constructing
the destination ref, with one supported placeholder:

| Placeholder | Substituted with |
| --- | --- |
| `{source_repo}` | The source repository path verbatim, e.g. `team-payments/api`. |

Anything that isn't a placeholder is treated as literal text. The
template is rendered once per job, so the same source path always
produces the same destination repo (this is a property the engine's
deterministic `Job.ID` relies on for resumability).

**Default.** If you omit the field on a route — or leave it as the empty
string — it defaults to `"{source_repo}"`, preserving the source path
1:1 at the destination.

**Common patterns.**

| Template | Source repo | Destination repo |
| --- | --- | --- |
| `"{source_repo}"` (or omitted) | `team-payments/api` | `team-payments/api` |
| `"platform/{source_repo}"` | `infra/golang` | `platform/infra/golang` |
| `"mirror/{source_repo}"` | `vendor/redis` | `mirror/vendor/redis` |
| `"{source_repo}-staging"` | `team-payments/api` | `team-payments/api-staging` |

**Why you might want a template.**

- **Namespace separation.** Prepend a prefix per source-team or
  source-environment so destination ECR repos sort cleanly in the AWS
  console: `platform/infra/golang`, `team-payments/team-payments/api`,
  etc. The destination IAM role's permission boundary can then be
  scoped to the prefix in `ecr_repository_name_prefixes` (Terraform
  destination module).
- **Multi-source disambiguation.** If you migrate from two source
  registries that both have a `nginx` repo, a template like
  `"corp-{source_repo}"` and `"vendor-{source_repo}"` (one per source
  registry's MigrationRun) keeps them apart at the destination.
- **Repository creation template alignment.** ECR's repo creation
  templates fire on prefix match. If your platform team has a template
  configured for `platform/*` (with specific encryption + lifecycle
  rules), routing `infra/*` images through `"platform/{source_repo}"`
  picks up those settings on first push.

**What it does NOT do.**

- It cannot reshape the source path itself. `{source_repo}` is opaque
  to the template engine — there's no `{team}` / `{repo}` slicing and
  no regex capture groups.
- It does not affect the **tag** of the destination image. Tags are
  preserved 1:1 from source to destination (`v1` stays `v1`,
  `release-2026-05` stays `release-2026-05`). The template only shapes
  the repo path.
- It is not a router. The route's `match` pattern decides which
  template runs; the template itself can't choose between accounts or
  regions.

**Validation.** The template is rendered only at copy time; there's no
upfront syntax check. A template like `"{soruce_repo}"` (typo) will
produce a destination repo named literally `{soruce_repo}`, and ECR
will create that as a repository. Watch your dry-run output before
committing — `image-mover-bulk plan -f migration.yaml` prints the
rendered destination ref for each job.

**Worked example.** Given the routes above and source repo
`team-payments/api`, the destination is
`222222222222.dkr.ecr.us-east-1.amazonaws.com/team-payments/api`.
For source repo `infra/golang`, the destination is
`111111111111.dkr.ecr.us-west-2.amazonaws.com/platform/infra/golang`.
For `vendor/legacy-thing`, no rule matches, so the default sends it to
`111111111111.dkr.ecr.us-west-2.amazonaws.com/vendor/legacy-thing`.

**Creating the ConfigMap from a file:**

```sh
kubectl -n image-mover create configmap image-mover-routes \
  --from-file=routes.yaml=./my-routes.yaml \
  --dry-run=client -o yaml | kubectl apply -f -
```

Or inline in a manifest — see [`config/samples/routes-configmap.yaml`](config/samples/routes-configmap.yaml)
for a working example.

**Updating routes.** The ConfigMap can be edited at any time, but the
operator only reads it during the **planning phase** of a CR. Existing
in-flight migrations finish using the routes they were planned with;
new MigrationRuns pick up the latest content.

## Submitting a migration

Minimum viable spec — every required field, nothing optional:

```yaml
apiVersion: imagemover.example.com/v1alpha1
kind: MigrationRun
metadata:
  name: cutover-2026-q2
  namespace: image-mover
spec:
  migrationId: cutover-2026-q2
  source:
    url: https://registry.internal.example.com
    authSecretRef:
      name: source-creds
      namespace: image-mover
  routesConfigMapRef:
    name: image-mover-routes
    namespace: image-mover
```

That migrates **every image** in the source registry, with default
filters (none), default concurrency (32 workers), and default retries
(5 attempts, exponential backoff).

Apply it:

```sh
kubectl apply -f cutover.yaml
```

For a richer example that includes filters, concurrency tuning, and
retries, see [`config/samples/imagemover_v1alpha1_migrationrun.yaml`](config/samples/imagemover_v1alpha1_migrationrun.yaml).

For your **first** run against a new source/destination pair, set
`spec.dryRun: true`. The operator computes the plan and writes
`status.totals.planned` without copying any bytes. Inspect, then
delete-and-recreate without `dryRun`.

## Monitoring a run

A migration moves through a phase machine:

```
"" → Pending → Planning → Running → Succeeded | Failed
                              │
                              └→ Paused (when spec.pause: true) → Pending → ...
```

### Quick check

```sh
kubectl -n image-mover get migrationrun
# NAME              PHASE    PLANNED   SUCCEEDED   FAILED   AGE
# cutover-2026-q2   Running  4321      1980        3        12m
```

### Detail

```sh
kubectl -n image-mover describe migrationrun cutover-2026-q2
```

Key fields in `.status`:

| Field | Meaning |
| --- | --- |
| `phase` | Current state: `Pending`, `Planning`, `Running`, `Succeeded`, `Failed`, `Paused` |
| `totals.planned` | Total jobs the planner identified |
| `totals.succeeded` | Jobs that copied successfully |
| `totals.skipped` | Jobs short-circuited by resumability (already at destination) |
| `totals.failed` | Jobs that gave up after `spec.retries.maxAttempts` |
| `totals.inProgress` | Workers currently mid-copy (= planned − terminals) |
| `summaryArtifactURL` | `s3://...` to the per-run CSV+JSON; populated on terminal phase |
| `conditions` | k8s-style condition list (`Planned`, `Running`, `Paused`) |
| `startedAt` / `completedAt` | Wall-clock timestamps |

### Streaming progress

```sh
# Watch the CR.
kubectl -n image-mover get migrationrun cutover-2026-q2 -w

# Tail per-job log lines from the operator pod (planner/runner activity
# and, in --execution-mode=in-pod, every job transition).
kubectl -n image-mover logs deploy/image-mover-operator -f \
  | jq 'select(.migration_id == "cutover-2026-q2")'
```

### Watching the worker fleet (scaleout mode)

In the default `--execution-mode=scaleout`, per-job log lines come
from the worker pods, not the operator. Tail them all at once with a
label selector:

```sh
# All workers for one run, follow new pods as they come up.
kubectl -n image-mover logs -f \
  -l imagemover.example.com/migration-id=cutover-2026-q2 \
  --max-log-requests=100 --tail=20

# Or list them and pick one.
kubectl -n image-mover get pods \
  -l imagemover.example.com/migration-id=cutover-2026-q2,app.kubernetes.io/component=worker
```

The dashboard's RunDetail page shows the same fleet visually, plus a
live job-state heatmap and per-worker throughput line. See the
[Dashboard](#dashboard-web-ui) section.

### Prometheus

The operator exposes `/metrics` over HTTPS on port 8443
(`metricsService.enabled` defaults to true in the chart). Useful queries:

| Metric | Use |
| --- | --- |
| `image_mover_bulk_run_progress{migration_id="cutover-2026-q2"}` | Fraction 0.0–1.0 of jobs in terminal state |
| `rate(image_mover_jobs_total{status="Succeeded"}[1m])` | Throughput |
| `image_mover_throttle_total{dest_account="222222222222"}` | 429 responses observed *from* ECR |
| `image_mover_rate_limited_total{kind="dest",dest_account="222222222222"}` | Worker-side waits the operator inserted *before* hitting ECR |
| `histogram_quantile(0.95, image_mover_job_duration_seconds_bucket{status="Succeeded"})` | p95 per-job time |

`image_mover_throttle_total` (ECR pushed back) and
`image_mover_rate_limited_total` (operator self-throttled) answer different
questions. If `rate_limited_total{kind="dest"}` is climbing while
`throttle_total` stays at zero, the operator is doing its job — the cap
absorbed the spike before ECR had to. If `throttle_total` is climbing,
either `perDestAccountPushesPerSec` is set too high or another workload
in the same account is consuming the quota.

### End-of-run summary

When the migration reaches a terminal phase, a CSV and JSON artifact land
in S3 at `s3://<summary-bucket>/image-mover/<migration_id>/`. The CSV has
one row per job with frozen column order — auditors and downstream tools
can depend on it.

```sh
URL=$(kubectl -n image-mover get migrationrun cutover-2026-q2 \
  -o jsonpath='{.status.summaryArtifactURL}')
aws s3 cp "$URL" -                  # JSON to stdout
aws s3 cp "${URL%/summary.json}/summary.csv" -  # CSV
```

## Dashboard (web UI)

The Image Mover Dashboard is a separate Helm chart that surfaces
MigrationRun phase, per-destination-account metrics, scale-out
worker fleet, per-job heatmap, and pre-flight checks in a browser.
It's the answer to "which account is the bottleneck?" and "did
my workers actually parallelize?" — the questions kubectl can't
quickly answer.

It's read-only plus a pause/unpause toggle. It does **not** replace
`kubectl apply` for creating CRs; that path stays.

### Install

```sh
# Build + push the dashboard image to ECR in one step. Defaults:
# account 820537372947, region us-east-2, repo image-mover-dashboard,
# tag pulled from the chart's appVersion (currently v0.3.3). Override
# ECR_* / DASHBOARD_ECR_* vars as needed.
make dashboard-docker-buildx-ecr

# Install the chart. The buildx target prints the exact --set lines
# to use; this is the smoke-account default.
helm install image-mover-dashboard deploy/helm/image-mover-dashboard \
  -n image-mover-dashboard --create-namespace \
  --set image.repository=820537372947.dkr.ecr.us-east-2.amazonaws.com/image-mover-dashboard \
  --set image.tag=v0.3.3 \
  --set prometheus.url=http://prometheus-server.prometheus.svc:80 \
  --set summary.region=us-east-2
```

`jobsAPI.url` defaults to the in-cluster operator Service URL
(`http://image-mover-operator.image-mover.svc.cluster.local:8082`),
which the operator chart now creates by default. If you ran the
operator chart with `controller.jobsAPI.enabled=false` or installed
it in a non-default namespace, override `jobsAPI.url` accordingly.
The full values reference is in
[`deploy/helm/image-mover-dashboard/README.md`](deploy/helm/image-mover-dashboard/README.md).

### Access

v1 has no Ingress and no authentication. Reach the dashboard via
`kubectl port-forward`:

```sh
kubectl -n image-mover-dashboard port-forward \
  svc/image-mover-dashboard 8080:8080
# then open http://localhost:8080
```

This is appropriate for cluster-admin operators on dev/staging
clusters; **do not expose via Ingress or LoadBalancer** without
adding authentication first. That gate ships in v2.

### What each page shows

- **Runs list (`/`)** — every visible MigrationRun as a row, with a
  phase pill, stacked progress bar (succeeded/skipped/failed/
  remaining), throughput, and bytes copied. Above the table sits the
  Bento KPI strip (operator-wide totals) and a **scale-out
  pre-flight tile** that probes operator args, Pushgateway
  reachability, and node capacity vs configured workers. The tile
  collapses to a single-line "ready" pill when every check is OK and
  expands to a per-row list otherwise. Click a row to drill in;
  click the pause icon to toggle `spec.pause`.
- **Run detail (`/runs/<ns>/<name>`)** — header strip with the run's
  identity, phase, and an "Open in S3 console" deep-link to the
  summary artifact; conditions block (the visual anchor on Failed
  runs); spec summary with a collapsible routes ConfigMap; the
  **worker fleet** panel (per-run K8s Job + worker pods table — name,
  node, phase, age); a **live job-state heatmap** (one cell per
  planned job, refreshed every 5s, click to pin details); a
  **per-worker throughput** chart (one cumulative line per worker pod —
  each pod's running succeeded-count — scoped to the run's
  `migration_id`); the per-destination-account table; charts; referrers
  panel; and the failed-jobs pointer panel. Per-run charts use
  **cumulative** counters (not per-second rate): they plot from the
  first Prometheus scrape, climb through the run, and freeze at the
  final tally on completion — rate() needs two scrapes and only appears
  near the end on short runs, then decays to zero afterward.
- **Analytics (`/analytics`)** — operator-wide observability.
  LIVE/1H/6H/24H window selector, four KPI cards with sparklines,
  jobs-by-status chart, throttling chart (operator self-throttle
  bars vs. upstream 429 line), and active-run small-multiples.

### Reading the per-account table

The table answers "which destination account is in trouble?". One
row per `dest_account` with:

- **Succeeded / Skipped / Failed** — counts from
  `image_mover_jobs_total`.
- **Bytes pushed** — `image_mover_bytes_copied_total`.
- **Throttle** (cumulative count) — 429s observed *from* upstream
  registries (ECR pushed back). Non-zero gets the row a tertiary
  left-edge accent. If this is climbing while rate-limited stays at
  zero, your `perDestAccountPushesPerSec` is set too high or another
  workload is consuming the account's quota.
- **Rate-limited** (cumulative count) — operator-side waits inserted
  *before* hitting ECR (the engine's token bucket absorbed the spike).
  A growing rate-limited count with zero throttle is the healthy
  signature: the limiter is doing its job. Note the limiter is
  *per-worker-pod*, so it only engages when a single worker's job
  arrival rate exceeds `perDestAccountPushesPerSec`.
- **Auth refresh** — `ok` and `error` counts of ECR
  `GetAuthorizationToken` outcomes. Sustained `error` means the
  `sts:AssumeRole` path is unhealthy.

### S3 summary deep-links

The dashboard pod has zero AWS credentials in v1. When a run is
terminal and `.status.summaryArtifactURL` is set, the dashboard
parses the raw `s3://<bucket>/<key>` and renders an "Open in S3
console" button that deep-links to
`https://<region>.console.aws.amazon.com/s3/object/...`. Users
authenticate via whatever AWS path their browser already has (SSO,
console login). The bucket region comes from the chart's
`summary.region` value.

The Failed Jobs panel uses the same path: a click takes you to the
artifact, where the AWS console renders the CSV natively with one
row per job.

### Known limitations

- **No authentication, no Ingress.** Port-forward only. A future
  release will add oauth2-proxy + per-user RBAC.
- **Per-account table is operator-wide, not per-run.** Engine
  doesn't apply `migration_id` as a Prometheus label on the
  per-account counters yet — the top remaining gap.
- **Job heatmap caps at 5,000 cells.** Larger runs degrade to
  summary counts only. A top-N filter for very large migrations is
  on the roadmap.
- **No multi-cluster aggregation.** One dashboard instance per
  cluster.

PRD `docs/06-prd-dashboard.md` §9.5 lists every cut with the future
path that would close it.

### Verifying the deployed version

`http://localhost:8080/api/config` returns `{"version": "<X.Y.Z>"}`,
which the page footer also displays. Use that to confirm a
`helm upgrade` actually rolled out.

## Rate limiting

The engine has two token-bucket rate limiters that gate work *before* it
reaches a registry:

| Field | Default | Scope |
| --- | --- | --- |
| `concurrency.perDestAccountPushesPerSec` | `8` | Per destination AWS account, applies to `Copy` + each `CopyReferrer` |
| `concurrency.perSourcePullsPerSec` | `0` (unlimited) | Global across all destinations, applies to every logical pull operation |

Both limiters use a burst size of `max(1, rate/2)` so a sudden ramp-up of
parallel workers can't drain a full second's worth of tokens before the
bucket starts refilling. Setting either field to `0` disables that
limiter entirely.

### Why the dest default is 8, not 10

Amazon ECR's documented quotas (us-east-1, 2026) include:

| API | Default quota |
| --- | --- |
| `PutImage` | **10 TPS per account/region** |
| `BatchGetImage`, `GetDownloadUrlForLayer` (read) | 2,000 / 1,500 TPS |
| `InitiateLayerUpload`, `UploadLayerPart`, `CompleteLayerUpload` | 200 / 1,000 / 200 TPS |

`PutImage` is the binding constraint — every parent image and every
referrer manifest is one `PutImage`. Layer-side APIs are 20× higher and
the operator's worker pool can't realistically saturate them.

The default `perDestAccountPushesPerSec: 8` leaves a 20% headroom under
AWS's 10 TPS so retries (which also count against the quota) don't
immediately re-trip ECR's throttler. If you raise this to 10 you may see
`image_mover_throttle_total` climb under sustained load. If you raise it
above 10, you're betting on AWS's undocumented burst behavior — possible,
not portable.

### Why the source default is unlimited

Distribution doesn't publish a quota, and most self-hosted Distribution
deployments are sized to handle far more reads than they're typically
asked to do. Leave this off until you have evidence (5xx responses, slow
reads from your registry's metrics) that the source is the bottleneck.

### Tuning the limits

Start with the defaults. If you need to push faster:

1. Confirm your account-region's actual `PutImage` quota in the AWS
   Service Quotas console — it may have been raised.
2. Raise `perDestAccountPushesPerSec` toward (but not above) the quota.
3. Watch `image_mover_throttle_total` and the per-account 429 count from
   ECR's own CloudWatch metrics.

If you need to push slower (cohabiting with another workload in the
account), lower the field. The CR's spec is otherwise immutable, so to
re-tune mid-run you have to `pause: true` and then unpause — the engine
replans from spec on resume and picks up the new value. For routine
cases, set the right value at creation time.

## Tuning worker resources for large images

In `--execution-mode=scaleout` each worker pod runs a single container
whose CPU and memory are set on the chart's
`controller.scaleout.workerResources` block. The defaults are:

| Field | Default | Why |
|---|---|---|
| `requests.cpu` | `500m` | Workers are I/O-bound; half a core is enough to keep the goroutines that feed `remote.Write` busy without starving the node. |
| `requests.memory` | `256Mi` | Steady-state footprint for the engine + go-containerregistry's per-layer state, with headroom. |
| `limits.cpu` | `2` | Burstable for short windows when many parallel layer uploads finalize at once. Not the bottleneck — the NIC is. |
| `limits.memory` | `1Gi` | **Sized for typical OCI images (≤500 MiB layers).** |

The copier streams layer bytes source → destination via
`go-containerregistry`'s `remote.Image` + `remote.Write`; a single
layer's bytes never need to fit in memory, even for a 5 GiB layer. But
the upload path holds a few buffers per concurrent layer plus
manifest/config state, and a manifest with many large layers being
uploaded in parallel can push the steady-state footprint into the
half-gigabyte range.

**Bump `limits.memory` to `2Gi` (or higher) when:**

- Any image in the migration has individual layers ≥1 GiB.
- The migration includes monolithic ML model images, layered base OS
  images, or anything else where a single `Layer.Size` is in the
  gigabyte range.
- You see `OOMKilled` in the worker pod's last-state condition or the
  node's kernel logs after a worker crash.

```sh
helm upgrade image-mover-operator deploy/helm/image-mover-operator \
  -n image-mover \
  --reuse-values \
  --set controller.scaleout.workerResources.limits.memory=2Gi
```

The override is per-field — you can bump just `limits.memory` without
spelling out the other three values; the operator merges your override
on top of the defaults at Job-creation time. CPU defaults rarely need
adjustment; the I/O is the bottleneck for any realistic source/dest
pair.

If you're sizing for a specific image set, watch
`container_memory_working_set_bytes` on the worker pods during the
first run and pad ~50% above the observed peak.

## Pausing and resuming

`spec.pause` is the **only** field you can change after creation. Setting
it to `true` halts dispatch of new jobs:

```sh
kubectl -n image-mover patch migrationrun cutover-2026-q2 --type=merge \
  -p '{"spec":{"pause": true}}'
```

The operator transitions the CR to `Phase: Paused` and cancels its
snapshot tracking. **In-pod mode:** the in-process worker pool is
cancelled and in-flight copies finish before the workers exit.
**Scaleout mode:** worker pods continue to drain whatever they've
already claimed but stop receiving new claims once their lease
expires (the manifest is still in DDB, but the operator is no
longer the lifecycle owner). The K8s Job is not deleted on pause —
unpause picks up where the workers left off via the resumability
fast path.

```sh
kubectl -n image-mover patch migrationrun cutover-2026-q2 --type=merge \
  -p '{"spec":{"pause": false}}'
```

The CR returns to `Pending`, the planner re-runs, and the engine's
resumability check (per-job `state.Get` against DynamoDB) skips every job
that already finished. Net cost of pause/resume: one DDB GetItem per
already-done job, plus the time to recompute the plan from the source's
current catalog.

You cannot pause a `Succeeded` or `Failed` migration. Setting `pause: true`
on a terminal CR is a no-op.

## Filters

By default `MigrationRun` migrates **everything** in the source registry
that matches a route (i.e. everything, since the default route is the
catch-all). Production runs usually scope this with `spec.filters`.

| Field | Type | Behavior |
| --- | --- | --- |
| `includeRepos` | `[]string` | Glob list. Empty = match all repos. |
| `excludeRepos` | `[]string` | Glob list. Subtracted from includes. |
| `includeTags` | `[]string` | Glob list. Empty = match all tags. |
| `excludeTags` | `[]string` | Glob list. Subtracted from includes. |
| `maxAgeDays` | `int32` | Skip images whose manifest config `created` field is older than N days. 0 disables. |
| `minLastPullDays` | `int32` | Skip images not pulled in the last N days. Sourced from Distribution access logs; if that pipeline is unavailable, the filter degrades to "admit all" with a warning. |

Globs are `path.Match` semantics — `*` does NOT cross `/`. Repos and tags
are evaluated independently: a repo passes if it matches at least one
include and no excludes, similarly for tags.

**Examples.**

Migrate only one team's repos:

```yaml
filters:
  includeRepos:
    - "team-payments/*"
```

Migrate everything except scratch and tmp images:

```yaml
filters:
  excludeRepos:
    - "*/sandbox/*"
    - "scratch/*"
  excludeTags:
    - "*-tmp"
    - "*-rc-*"
```

Migrate only release tags from images updated in the last year:

```yaml
filters:
  includeTags:
    - "v*"
    - "release-*"
    - "main"
    - "latest"
  maxAgeDays: 365
```

## Multi-account migrations

The operator runs in **one** EKS cluster, in **one** AWS account
("operator account"). Migrations can write to **many** destination
accounts in parallel. Each destination account needs its own per-account
IAM role.

### How cross-account role assumption works

Three IAM principals participate per destination account, in this order:

1. **The operator pod's identity.** Provisioned via EKS Pod Identity:
   the operator's `ServiceAccount` is bound to an IAM role in the
   operator account (`image-mover-operator` by default). Pod Identity
   injects credentials into the pod automatically; the operator code does
   not handle long-lived AWS credentials.
2. **The destination-account role.** A role with the same name in every
   destination account (`image-mover` by default, set via the chart's
   `controller.ecrRoleName`). Its trust policy lists the operator role's
   ARN as the only principal allowed to assume it, plus the actions
   `sts:AssumeRole` and `sts:TagSession`. The role's permissions are
   scoped to ECR push/pull on the configured repo prefixes.
3. **ECR's authorization token.** Returned by `ecr:GetAuthorizationToken`
   when called with the assumed-role credentials.

When the operator copies an image to a destination account, the
sequence inside the engine's destination-keychain is:

```
Pod Identity creds  ──sts:AssumeRole──▶  arn:aws:iam::<dest>:role/image-mover
                                                  │
                                                  └─ecr:GetAuthorizationToken──▶ "AWS:<password>"
                                                                                       │
                                                                                       └─ used as basic auth
                                                                                          for crane push
```

A few properties worth knowing because they shape what failures look like:

- **Tokens are cached per (account, region) for ~12 hours.** The first
  push to an account-region pair pays the full STS+ECR round trip.
  Subsequent pushes — even in a separate `MigrationRun` — reuse the
  cached token until ~15 minutes before expiry. So a 5,000-image run
  to a single destination account does at most one AssumeRole.
- **`sts:TagSession` is required on both ends.** EKS Pod Identity always
  attaches session tags to the operator's session, and those tags
  propagate through role chaining. If the destination role's trust
  policy permits only `sts:AssumeRole` and not `sts:TagSession`, every
  AssumeRole call fails with `AccessDenied`. Both the operator's
  permission policy and the destination's trust policy include
  `sts:TagSession` by default in the Terraform modules.
- **Optional externalId pinning.** Pod Identity injects a deterministic
  externalId of the form
  `<region>/<operator-account>/<cluster-name>/<namespace>/<service-account>`.
  Setting `expected_external_id` on the destination Terraform module
  pins the trust policy to that specific Pod Identity association — no
  other principal in the operator account, even one that gains
  `sts:AssumeRole` on the destination ARN, can use the role. Strongly
  recommended for production multi-account deployments.
- **No long-lived credentials anywhere.** The operator never holds an
  ECR password longer than the cached token's lifetime, never writes one
  to disk, and never accepts one as a chart value. AWS credentials
  arrive via Pod Identity, are exchanged via STS, and are dropped from
  the keychain when the cached token expires.

What this means for failure modes:

| Symptom | Look at |
| --- | --- |
| All pushes to one account fail with `AccessDenied` from `sts:AssumeRole` | Destination role's trust policy missing `sts:TagSession`, wrong operator role ARN as principal, or wrong externalId condition. |
| All pushes to one account fail with `AccessDenied` from `ecr:*` | Destination role's permission policy doesn't cover the repo prefix you're routing to. |
| First push to an account is slow, subsequent pushes are fast | Normal — the first call goes through `sts:AssumeRole` + `ecr:GetAuthorizationToken`. The cache amortizes the cost. |
| Spike in `image_mover_destination_auth_refresh_total` near the 12-hour mark | Normal token refresh. The metric exists so you can spot abnormal rates (e.g., a misconfigured cache forcing every-job refreshes). |
| `InvalidIdentityToken: No OpenIDConnect provider found` | The pod is using IRSA, not Pod Identity, and the cluster doesn't have an IAM OIDC provider configured. Either install the Pod Identity Agent add-on or configure IRSA properly. The operator chart's helm values from the operator Terraform module suppress the IRSA annotation when `pod_identity` is set. |

### One-time per destination account: provision the role

The operator's pod identity does `sts:AssumeRole` into a role in each
destination account. The role's name must match `controller.ecrRoleName`
in the operator's helm values — typically `image-mover`, the same name
in every account.

The Terraform module [`deploy/terraform/modules/destination/`](deploy/terraform/modules/destination/)
creates this role. For each destination account, run:

```sh
cd deploy/terraform/modules/destination
terraform apply \
  -var operator_role_arn=arn:aws:iam::111111111111:role/image-mover-operator \
  -var role_name=image-mover \
  -var ecr_repository_name_prefixes='["team-payments/*", "infra/*"]'
```

(Configure your `provider "aws"` to authenticate to that destination
account — usually via `assume_role` to a Terraform-deploy role per
account. See `deploy/terraform/README.md` for the multi-account layout.)

The module:

- Creates an IAM role trusted **only** by the operator role's ARN.
- Grants ECR push/pull scoped to your repo prefixes.
- Adds `sts:TagSession` to the trust policy (Pod Identity always
  forwards session tags; without `TagSession` the AssumeRole call fails).
- Optionally pins the trust to an EKS Pod Identity externalId via
  `expected_external_id` (recommended for production).
- Optionally creates an ECR repository creation template so create-on-push
  works (`ecr_repository_creation_template_enabled = true`).

Once the role exists in each destination account, **add those account
IDs to the operator role's `destination_account_ids`** (in the operator
module's tfvars) and re-apply. That grants the operator role
`sts:AssumeRole` on each destination role's ARN.

### Routing rules across accounts

Once the IAM is in place, multi-account routing is just a YAML edit:

```yaml
# routes.yaml
default:
  account: "111111111111"
  region: "us-west-2"
  dest_repo_template: "{source_repo}"

rules:
  - match: "team-payments/*"
    account: "222222222222"
    region: "us-east-1"

  - match: "team-platform/*"
    account: "333333333333"
    region: "eu-west-1"

  - match: "infra/*"
    account: "111111111111"
    region: "us-west-2"
    dest_repo_template: "platform/{source_repo}"

  - match: "vendor/*"
    account: "444444444444"
    region: "us-east-2"
```

Update the ConfigMap, then submit a `MigrationRun` covering all of them:

```yaml
apiVersion: imagemover.example.com/v1alpha1
kind: MigrationRun
metadata:
  name: cutover-2026-q2-everywhere
  namespace: image-mover
spec:
  migrationId: cutover-2026-q2-everywhere
  source:
    url: https://registry.internal.example.com
    authSecretRef: { name: source-creds, namespace: image-mover }
  routesConfigMapRef:
    name: image-mover-routes
    namespace: image-mover
  concurrency:
    workers: 64                           # bumped to keep all 4 accounts busy
    perDestAccountPushesPerSec: 8         # cap per account; raise after watching ECR throttle metric
```

A single run hits all four destination accounts in parallel. The engine
fetches each ECR auth token lazily and caches it per `(account, region)`
for the token's lifetime (~12 hours), so even thousands of cross-account
pushes pay only one `sts:AssumeRole` + `ecr:GetAuthorizationToken` per
account-region pair.

### Per-team scoped runs

You can also run multiple parallel CRs, one per team prefix, instead of
one big CR. The CRs run concurrently in the same operator pod, each with
their own worker pool. This is useful for:

- Independent ownership: team-payments operators see only their CR's
  status.
- Different filter scopes per team without conditional YAML.
- Independent pause/cancel without affecting other teams' migrations.

Resumability via DynamoDB is cross-CR, so re-running a team's CR after
the global one already migrated their images is a no-op (zero bytes
copied, every job marked Skipped).

## Referrers (signatures, SBOMs, attestations)

Cosign signatures, SBOMs, and attestations are **separate manifests**
with their own digests; they aren't transitively pulled by the parent
image's copy. The operator discovers and copies them automatically as
children of each parent migration.

Three discovery paths run in parallel for each parent image:

1. **OCI 1.1 Referrers API** — `GET /v2/<repo>/referrers/<digest>`. The
   modern standard; Distribution v3+ and ECR support it.
2. **OCI 1.1 fallback tag** — the bare `sha256-<hex>` tag. Cosign 2.x
   and oras attach push an OCI image index here listing every referrer.
3. **Legacy cosign tags** — `sha256-<hex>.{sig,sbom,att}`. Older cosign
   versions.

Results from all three are unioned and deduped by digest.

The CR's `status.totals.{referrersFound,referrersCopied,…}` aren't
exposed, but the per-job summary artifact has them under
`jobs[].referrers_*`.

**Toggles:**

- `spec.disableReferrers: true` — skip discovery + copy entirely. Use
  only for debugging. Stripping signatures from migrated images has
  security implications.
- `spec.includeReferrerTags: true` — by default the planner skips tags
  shaped like referrer artifacts (`sha256-<hex>` and the three suffixed
  variants) so they aren't migrated as top-level images. Set this to
  true if you have a non-cosign reason to use those tag patterns. Rare.

**A failed referrer fails its parent.** If the cosign signature for an
image fails to copy after retries, the parent's JobResult is `Failed`.
This is intentional — silently dropping signatures during migration
breaks downstream verification.

## Re-running and idempotency

Every job has a deterministic ID:

```
Job.ID = sha256(source_registry/source_repo@sha256:digest | dest_registry/dest_repo:tag)
```

The DynamoDB state table is keyed on this ID. The engine consults it
**before** every copy:

- Status `Succeeded` or `Skipped` → re-record without a copy. Effectively a no-op.
- Status `Failed` → retry from scratch.
- Not in DDB → fresh copy.

Practical implications:

- **Re-submitting the same `migrationId` after success is free** (modulo
  HEAD requests). Useful for verifying a migration completed.
- **Two MigrationRuns covering overlapping repos do not double-copy**.
  Whichever runs second sees the firsts results and skips.
- **Cross-product idempotency.** When the self-service product ships, it
  shares the same DDB table. A self-service pull of an image the bulk
  operator already migrated is a Skipped job, not a re-copy.
- **Tag rewrites trigger re-migration.** If a source tag is moved to
  point at a new digest, Job.ID changes, so the new digest gets
  migrated. The old digest's row remains in DDB.

## Common errors

### `phase: Failed`, condition `PlanFailed`

The planner couldn't build the job list. Common causes:

| Symptom | Likely cause |
| --- | --- |
| `secret <name> has neither {username,password} nor {token}` | Source-creds Secret keys don't match expected names. |
| `parse routes` | Routes ConfigMap YAML is malformed; check `kubectl get cm image-mover-routes -o yaml`. |
| `routes[N].account is required` | A route entry is missing `account`/`region`. |
| `Get https://...registry.../v2/`: TLS-related errors | Source URL uses `https://` but registry serves plain HTTP. Switch to `http://` (in-cluster traffic only) or front the registry with TLS. |

### `phase: Failed`, condition `Running` reason `JobFailures`

At least one job failed all its retry attempts. Inspect:

```sh
URL=$(kubectl -n image-mover get migrationrun <name> -o jsonpath='{.status.summaryArtifactURL}')
aws s3 cp "$URL" - | jq '.jobs[] | select(.status == "Failed")'
```

Each Failed job carries the specific error in its `error` field.

Common ECR errors:

- `NAME_UNKNOWN: The repository ... does not exist` — the destination
  account doesn't have a repository creation template that fires on
  `CREATE_ON_PUSH`. Provision one via the destination Terraform module
  (`ecr_repository_creation_template_enabled = true`).
- `AccessDenied`/`ThrottlingException` — IAM trust policy missing
  `sts:TagSession`, or you've hit ECR's API rate quota. Open AWS support
  to raise the quota.

### `phase: Running` for a long time with `succeeded` not advancing

Watch the operator logs for the affected migration_id. Common stalls:

- **Source registry slow or unauthenticated.** Manifest HEAD requests
  timing out. Check Distribution's logs.
- **AssumeRole failures.** No log line per job, but
  `image_mover_destination_auth_refresh_total{result="error"}` will tick.
  Check the destination role's trust policy.

### `referrers_found = 0` but I know the image is signed

Three plausible causes:

- **`spec.disableReferrers: true`** — referrer discovery is off.
- **Source registry doesn't support OCI 1.1 Referrers AND there's no
  fallback tag AND no legacy cosign tag.** The image is signed via some
  scheme the operator doesn't know about. Run `crane manifest <repo>:<sha256-digest-as-tag>` to confirm.
- **The signing tool wrote signatures to a different repo.** Some
  tooling stores signatures in a sibling repo, e.g. `<repo>/sigs`. The
  operator only checks the parent's repo. This isn't supported.

## Reference: full MigrationRun spec

```yaml
apiVersion: imagemover.example.com/v1alpha1
kind: MigrationRun
metadata:
  name: example
  namespace: image-mover
spec:
  # Required identity. Used in DDB row keys, S3 paths, logs, metrics.
  migrationId: example                          # required, immutable

  # Required: source registry.
  source:
    url: https://registry.internal.example.com  # http:// or https://
    authSecretRef:
      name: source-creds
      namespace: image-mover

  # Required: routes ConfigMap.
  routesConfigMapRef:
    name: image-mover-routes
    namespace: image-mover

  # Optional: filters narrow the migration scope. Empty = match-all.
  filters:
    includeRepos: ["team-*/*", "infra/*"]
    excludeRepos: ["*/sandbox/*"]
    includeTags:  ["v*", "release-*", "main", "latest"]
    excludeTags:  ["*-tmp", "*-rc-*"]
    maxAgeDays: 365
    minLastPullDays: 90

  # Optional: tune throughput. Defaults are conservative.
  concurrency:
    workers: 32                       # in-pod: goroutine count. scaleout: K8s Job parallelism (one pod per worker, each on a distinct node via hostname anti-affinity).
    perDestAccountPushesPerSec: 8     # token bucket per dest_account; default 8 (AWS PutImage quota is 10 TPS/account/region — 8 leaves retry headroom). 0 = unlimited.
    perSourcePullsPerSec: 32          # token bucket against the source registry, summed across all dests. 0 = unlimited (default).

  # Optional: classified-error retry policy.
  retries:
    maxAttempts: 5
    backoff: exponential              # exponential | constant
    initialDelay: 5s
    maxDelay: 5m

  # Optional toggles.
  dryRun: false                       # true = plan only, no copies
  disableReferrers: false             # true = skip cosign sigs / SBOMs / attestations
  includeReferrerTags: false          # true = treat sha256-<hex> tags as top-level
  pause: false                        # ONLY mutable spec field after creation
```

For more examples, see [`config/samples/`](config/samples/).
