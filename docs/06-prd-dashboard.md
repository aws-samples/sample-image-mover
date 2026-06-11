# PRD: Image Mover Dashboard

> **Status:** Draft. Targets the bulk migration product
> (`docs/01-prd-bulk-migration.md`). Self-service product
> (`docs/02-prd-self-service.md`) is out of scope for v1 but the data
> model is compatible and a per-tenant view can be added without a
> schema change.
>
> **Design principle for v1:** zero changes to the operator. The
> dashboard reads only what the operator already publishes —
> MigrationRun CRs, conditions, the existing Prometheus collectors,
> and the existing S3 summary artifact. Anything that would require
> a CRD field, a new metric label, or a new operator API surface is
> a v2 ask.
>
> **Access model for v1:** the dashboard has no authentication and
> no ingress. Operators reach it via `kubectl port-forward` to the
> dashboard's Service. This is appropriate for a dev/staging cluster
> with cluster-admin operators; it is **not** appropriate for
> multi-tenant or production exposure. Adding ingress + auth is a v2
> deliverable, intentionally separated from the read-only-data v1.

## 1. Summary

Operators today drive image-mover with `kubectl get migrationrun`, the
`image-mover-bulk` CLI, and a Prometheus dashboard if their cluster
already runs one. That works, but it puts three different surfaces in
front of an operator during a cutover, and none of them surface the
question that comes up most often: *which destination account is the
bottleneck?*

This PRD describes a lightweight in-cluster web UI that answers that
question and a handful of related ones without sending operators back
to `kubectl`. The UI ships as a separate Helm chart, is reached via
`kubectl port-forward` (no ingress, no authentication in v1), and
reads exclusively from two sources: the Kubernetes API (CRs and
conditions) and the operator's own Prometheus metrics endpoint.
There is **no new durable state**, **no DynamoDB access**, **no AWS
credentials**, and **no operator-side changes** in v1.

The product ships as **Image Mover Dashboard**. Helm chart name:
`image-mover-dashboard`, parallel to the existing
`image-mover-operator`.

## 2. Goals

| # | Goal |
| --- | --- |
| G1 | Reduce the kubectl-and-grep load during cutover. An operator should be able to triage "is the run progressing? are any destination accounts in trouble?" in under thirty seconds without leaving the browser. |
| G2 | Surface the per-destination-account view that no other tool has. This is the single biggest differentiator from "another generic K8s dashboard" and the design centerpiece. |
| G3 | Keep the install footprint minimal: one Deployment + one Service, helm-installable from the same chart repo as the operator. No Ingress, no new datastore, no sidecar, no CRD. |
| G4 | Read-only by default, with one explicit interactive affordance: pause/unpause a MigrationRun, mirroring the only mutable spec field. Everything else (create, edit, delete) stays in `kubectl`. |
| G5 | Remain truthful about its data sources. Anything the K8s API + Prometheus can't answer (per-job error breakdown, time-series beyond Prometheus retention, log streams) is either deferred to v2 or pointed at the appropriate first-class tool. |

## 3. Non-goals

| # | Non-goal | Why excluded |
| --- | --- | --- |
| NG1 | Per-job drill-down grid, active or terminal. Active-run row-level state lives in DynamoDB; terminal-run row-level state lives in the S3 summary artifact. v1 reads neither. The dashboard surfaces a deep-link to the S3 console for terminal runs and points at operator logs for active runs. v2 revisits whether to render the artifact in-app. |
| NG2 | A log stream pane fed from operator pod stdout. Mocked early but the data shape is wrong: controller-runtime emits per-reconciler logs, not per-CR logs, so a stream filtered to one MigrationRun would be sparse and noisy. Use Loki/CloudWatch/etc. with the existing `migration_id` log field for now. |
| NG2a | Any change to the operator: no new CRD fields, no new metric labels, no new operator endpoints, no log-format changes. v1 lives entirely on the existing surface. |
| NG3 | CR creation, editing, or deletion via the UI. Routes ConfigMap, source-creds Secret, and filter chains are non-trivial inputs; building a usable form for them is a separate product. `kubectl apply` stays the path. |
| NG4 | A worker-fleet panel showing per-pod CPU/memory/region. The system has one operator pod with N goroutines, not a fleet. The mock that proposed this view is rebadged in §6.4. |
| NG5 | A self-service tenant view. Per-user identity, per-tenant CR scoping, and request-style flows belong in the self-service product (`docs/02-prd-self-service.md`), not in the operator dashboard. |
| NG6 | Cross-cluster aggregation. One dashboard instance per cluster, period. Multi-cluster federation is a real problem worth a real PRD, not a hidden feature. |

## 4. Users and primary use cases

The same platform/ops persona who already owns `MigrationRun` CRs.
Familiar with kubectl, comfortable reading raw YAML, but in the middle
of a cutover they want a single page that answers two questions:

1. **Is the active run actually moving?** Phase + counts + throughput,
   plus enough context to know whether a stall is on our side or AWS's.
2. **Where are the failures concentrated?** By destination account,
   by error class, by repository prefix.

Secondary persona: the platform-team on-call engineer who didn't write
the routes ConfigMap and gets paged at 02:00 because a CR transitioned
to `Failed`. They need to triage without learning the system.

## 5. User stories

- *As a platform engineer*, I open the dashboard during a cutover and
  the active runs list refreshes itself; I don't have to reload the page.
- *As a platform engineer*, I click into a run and see one row per
  destination account, with the per-account jobs/bytes/throttle
  counters laid out side-by-side so I can spot which account is
  dragging the run.
- *As an on-call engineer*, I see a `Failed` run, click it, and the
  conditions block plus a grouped error summary tells me the failure
  class (auth / not-found / 5xx / network) within seconds.
- *As a platform engineer*, I pause a misbehaving run from the
  dashboard with one click and confirm the operator transitioned it
  to `Paused` without going to my terminal.
- *As an operator*, I export a snapshot of a finished run by clicking
  the "summary artifact" link, which deep-links to the existing S3
  CSV/JSON the operator already uploads.

## 6. Functional requirements

### 6.1 Pages

Three pages in v1:

1. **Runs list** (`/`) — index of all `MigrationRun` CRs visible to
   the dashboard, with phase/progress/throughput/copied per row.
2. **Run detail** (`/runs/<namespace>/<name>`) — single-CR drill-down
   with the per-destination-account table as the centerpiece.
3. **Analytics** (`/analytics`) — global Prometheus dashboard with
   throughput, latency percentiles, throttle vs. rate-limited
   breakdown, and a per-`migration_id` filter selector.

A fourth page, **Settings** (`/settings`), is reserved in the nav for
v2 (theme, refresh interval, time-window default). v1 ships with the
nav item disabled (or hidden behind a feature flag) to avoid promising
behavior we haven't built.

### 6.2 Runs list — data model

| UI element | Source | Notes |
| --- | --- | --- |
| Table row identity | K8s API: `MigrationRun.metadata.{namespace,name}` + `.spec.migrationId` | Display `migration_id` as the user-facing identifier. The mocked `MIG-9920-X1` style is a stand-in; the real value is whatever the operator set in spec. |
| Phase pill | `.status.phase` | Pending / Planning / Running / Paused / Succeeded / Failed. Pulsing dot only on Running; Paused is amber/static; Pending and Planning are muted with a small spinner glyph. |
| Progress matrix bar | `.status.totals.{succeeded,skipped,failed,planned}` | Stacked segment bar (succeeded → skipped → failed → remaining). Shimmer animation only on the leading segment of an active Running row. |
| Throughput | Prometheus: `rate(image_mover_jobs_total{migration_id=~"<id>"}[1m])` | Jobs per second over the last minute. Zero for terminal phases. Falls back to `—` if the metrics endpoint is unreachable. |
| Copied (bytes) | Prometheus: `sum(image_mover_bytes_copied_total{migration_id="<id>"})` | Cumulative bytes pushed for this run. The "X / Y" form ("8.4 TB / 10.1 TB") in the mock implies a known total — we don't have one, so display only the cumulative side ("8.4 TB"). |
| Started / Age | `.metadata.creationTimestamp` | Relative ("3m ago") with the absolute timestamp on hover. |
| Row action | Pause/unpause toggle, deep-link to detail | Only mutating action in v1. v1 has no per-user gating (§6.7); every user with port-forward access can pause. |

The Bento KPI strip from the mock is preserved with adjusted semantics:

| KPI tile | Source | Notes |
| --- | --- | --- |
| Active Runs | K8s API: count where `.status.phase ∈ {Pending, Planning, Running, Paused}` | |
| Global Throughput | Prometheus: `sum(rate(image_mover_jobs_total[1m]))` | Jobs per second across every active run. The mock displays "GB/s" — we report `j/s` to match the underlying metric, and a secondary "MB/s" line driven by `rate(image_mover_bytes_copied_total[1m])`. |
| Success Rate | Prometheus: `sum(image_mover_jobs_total{status="Succeeded"}) / sum(image_mover_jobs_total)` over a 24h window | The sparkline is the same ratio in 1h buckets. Falls back to "—" if no jobs in window. |
| Total Migrated | Prometheus: `sum(image_mover_bytes_copied_total)` | Lifetime cumulative. Resets on Prometheus retention rollover; that's a known limitation, called out in the user-facing footer. |

### 6.3 Run detail — data model

The most product-defining page. Layout proceeds top-to-bottom:

#### Header strip

- `migration_id`, namespace, age, started/completed timestamps, duration
- Phase pill (same vocabulary as the list)
- Pause/unpause toggle (the only mutating control on the page)
- Summary artifact link. Surfaced from `.status.summaryArtifactURL`,
  which the operator writes as a raw `s3://<bucket>/<key>` URL.
  The dashboard transforms it client-side into an AWS console deep-link
  of the form
  `https://<region>.console.aws.amazon.com/s3/object/<bucket>?region=<region>&prefix=<key>`.
  The button label is "Open in S3 console". A secondary "copy s3:// URL"
  affordance is provided for users not in an AWS-SSO context.
  The dashboard does **not** read the artifact itself — no IAM, no
  AWS SDK in the dashboard pod. The bucket region comes from the chart
  values (`summary.region`), set at install time to match the operator's
  region.

#### Conditions block

A flat list of `.status.conditions` entries, type/reason/message, with
the failed condition (if any) styled as the visual anchor of the page.
On a `Failed` run this is the first thing the operator reads —
`condition.type=Running, status=False, reason=JobFailures, message=12 job(s) failed`
already names the problem.

#### Spec summary

Read-only restatement of the spec in plain English so the operator
doesn't have to context-switch to YAML:

- Source: registry URL + auth secret reference (no values, just the
  ref name)
- Routes: ConfigMap reference + raw YAML in a collapsed code block.
  v1 does not parse the routes file in the dashboard; the
  authoritative parser is in the operator and we don't want to
  duplicate it. Operators who need to know "which rule maps where"
  expand the block.
- Filters: human prose ("includes `team-*/*` and `infra/*`, excludes
  `*-tmp`, max age 365 days, min last pull 90 days")
- Concurrency: workers, `perDestAccountPushesPerSec`,
  `perSourcePullsPerSec`. Annotated when defaults are in effect
  ("8 — default; AWS PutImage quota is 10 TPS")
- Toggles: `dryRun`, `disableReferrers`, `includeReferrerTags`

#### Per-destination-account table — the centerpiece

The differentiator. One row per `dest_account` that appears in the
metrics for this `migration_id`:

| Column | Source | Why it earns its column |
| --- | --- | --- |
| Account ID | Discovered from Prometheus label values: `dest_account` labels seen on `image_mover_jobs_total{migration_id="<id>"}` | The row's identity. We do **not** show region in v1 because it's not on the metric labels and reading it would require parsing the routes ConfigMap. Region is a v2 add. |
| Succeeded / Skipped / Failed | Prometheus: `image_mover_jobs_total{migration_id, dest_account, status}` | Three sub-columns or a compact `12 ✓ · 0 skip · 1 ✗` chip. |
| Bytes pushed | Prometheus: `image_mover_bytes_copied_total{migration_id, dest_account}` | |
| Throttle (429s observed) | Prometheus: `rate(image_mover_throttle_total{dest_account}[5m])` | The "ECR pushed back" axis. Non-zero is a yellow row highlight, sustained non-zero is amber. |
| Rate limited (operator self-throttle) | Prometheus: `rate(image_mover_rate_limited_total{kind="dest", dest_account}[5m])` | The "operator absorbed the spike before ECR could see it" axis. Non-zero is a normal cyan informational state. |
| Auth refresh status | Prometheus: `image_mover_destination_auth_refresh_total{account, result}` | Compact: counts of `ok` vs `error` results. Sustained `error` highlights the row. |

This table is the reason this product exists. Visual weight should
reflect that — it's the largest panel on the page, with full-bleed
horizontal rules between rows, and rows that have non-zero throttles
get a left-edge accent in the throttle color.

The `migration_id` label needs to be present on the per-account
metrics for this view to slice correctly. **Status of that today:**
the engine emits `migration_id` as a structured log field but does
**not** apply it as a Prometheus label on `image_mover_jobs_total`
(only `dest_account` and `status` are labels). This means v1 can
show the per-account table for the **whole operator** but cannot
scope it to a single `migration_id` without an engine change. That
contradicts the "no operator changes" rule.

**Resolution for v1:** scope the table by what we *can* slice —
display the table at the operator level on the analytics page, and
on the run detail page show only "this run's contribution" via
`image_mover_bulk_run_progress` and the run's `.status.totals`.
Operators who want the full per-account view click through to the
analytics page. This is a real capability cut from the v0 design;
called out explicitly here so we don't quietly redesign around it
later. Adding `migration_id` as a label is the single most
impactful operator change for v2.

#### Failed jobs panel

The panel is a pointer, not a grid. Two cases by phase:

- **Active or paused run** (`failed > 0` but no terminal artifact yet):
  Show the conditions block's `JobFailures` reason and a one-line
  pointer: "Per-job error detail will be available in the summary
  artifact when this run reaches a terminal phase. Until then, see
  operator logs in `<namespace>/<pod>` or filter logs by
  `migration_id=<id>`." No fake aggregation, no fabricated breakdowns.
- **Terminal run** with `summaryArtifactURL` set: prominent "Open
  failed jobs in S3 console" button, deep-linking to the artifact
  via the same client-side URL transformation used in the header. A
  one-line note tells the operator what they'll find there
  ("CSV with one row per job — `source_ref`, `dest_ref`,
  `dest_account`, `status`, `attempt_num`, `error`").

This is a real capability cut from the v0 design: v1 does not render
per-job rows, even for terminal runs. We accept that because (a) the
artifact is one click away and the AWS console renders CSVs natively,
(b) reading the artifact requires `s3:GetObject` which we've
explicitly chosen not to grant the dashboard pod, and (c) the single
operational question the per-job grid answered — "what's the failure
mode distribution?" — is better served by a future `error_class`
Prometheus label than by client-side aggregation of CSV rows. v2
revisits.

#### Referrers panel

Mirroring the existing engine metrics:

- Discovered / Copied / Skipped / Failed by kind (signature / SBOM /
  attestation / other), from `image_mover_referrers_total`.
- Discovery method breakdown (`referrers_api / fallback_tag /
  tag_scheme / none`) from `image_mover_referrer_discovery_total`.

A run with `referrers_found = 0` for an image catalog known to be
signed already has a runbook entry; this panel makes it self-evident
in the UI by showing "0" against "none" methods.

#### Charts (last hour, polling)

Three time-series, each scoped to this `migration_id`:

1. Jobs/sec stacked area, by status (succeeded / skipped / failed)
2. p50 / p95 job duration line
3. Throttle rate (ECR 429s) and rate-limited rate (operator
   self-throttle) overlay — same chart, two series, distinct colors.
   This is the overlay the analytics-page mock got the labels
   reversed on; we get them right here.

### 6.4 Analytics — data model

Same structure as the mock with three corrections:

| Mock element | v1 treatment |
| --- | --- |
| Total Throughput, Error Rate, P95 Latency | Keep, but **P95 Latency** is in seconds (`s`), not milliseconds. Buckets are 0.5–300s per the histogram in `pkg/mover/metrics`. |
| Active Workers `842 / 1000` | **Cut.** Replaced with **Active MigrationRuns** (count of CRs in non-terminal phase). Same visual treatment, accurate semantics. |
| Active Worker Nodes table | **Cut.** Replaced with **Active runs (small multiples)** — one tile per active CR with phase pill + sparkline of last-hour throughput. Click-through to the run detail page. The fleet-of-workers mental model in the mock doesn't match the system; this rebadging keeps the visual real estate while pointing it at something we have. |
| Throttling Analysis chart, "Throttle Rate (Req/s)" + "Rate Limited (Errors/s)" | Labels swapped: bars are `image_mover_rate_limited_total` (operator self-throttle, proactive), line is `image_mover_throttle_total` (429 errors observed from upstream). The mock had these reversed. |
| LIVE / 1H / 6H / 24H window selector | Keep as-is. LIVE polls at 5s (matching §6.5); the others are static range queries. |
| `migration_id` filter | **Add.** A combo-box at the top of the analytics page that scopes every chart and KPI to one `migration_id` (or "all"). Without this, multi-cutover environments produce charts that mix unrelated runs. |

### 6.5 Refresh model

| View | Refresh strategy |
| --- | --- |
| Runs list | K8s `watch` on `MigrationRun` (server-sent events from the dashboard backend, see §6.6). Prometheus tiles re-poll every 15s. |
| Run detail | K8s `watch` on the single CR. Prometheus charts poll on the same 15s cadence. The pause toggle issues an immediate `PATCH` and waits for the watch event to confirm. |
| Analytics | Pure Prometheus polling at 15s; LIVE mode polls at 5s. |

The dashboard backend holds one shared K8s watch + one Prometheus
scrape connection, fanning out to browser tabs via SSE. This is the
"keep the install footprint minimal" goal expressed in code: no
Redis, no per-tab connection storm to the API server.

### 6.6 Architecture

```
                ┌─────────────┐
                │  Browser    │   reached via `kubectl port-forward`
                │  React SPA  │   (plain HTTP, no ingress, no auth)
                └─────┬───────┘
                      │ HTTP, SSE for realtime
                      ▼
                ┌─────────────┐
                │  Dashboard  │   Separate chart + Deployment
                │  pod (Go)   │   from image-mover-operator;
                │  serves     │   single Go binary serves both the
                │  static     │   JSON API and the static frontend
                │  + JSON     │   bundle.
                └──┬─────┬────┘
                   │     │
        K8s API ◄──┘     └──► Cluster Prometheus
                              (or operator's /metrics)

   AWS S3 console: not accessed by the dashboard. The summary
   artifact URL from .status.summaryArtifactURL is rendered as a
   client-side deep-link the user clicks; the dashboard never
   reads the bucket itself.
```

The dashboard pod has **no AWS credentials** in v1. No Pod Identity
association, no IRSA, no IAM role. Everything outside the cluster is
either a hyperlink (S3 console) or a query against in-cluster
Prometheus.

- **Frontend**: single-page app, React + Tailwind, color tokens lifted
  from the mocks. Built into a static bundle and served by the same
  dashboard pod that serves the JSON API (Go's `http.FileServer`
  behind the backend's mux; the binary takes a `--static-dir` flag).
  No CDN, no third-party JS calls — runs in air-gapped environments.
  During implementation, use the **stitch MCP server**
  (`mcp__stitch__*` tools) for screen mock generation, design-system
  extraction from the existing Tailwind tokens, and component variant
  exploration. The mocks the user supplied are the design-system
  source of truth; stitch helps when we need new screens (e.g. error
  states, empty states) consistent with that system.
- **Backend**: small Go binary (~250 LoC of HTTP handlers) that
  multiplexes K8s watch + Prometheus queries. Runs as a separate
  Deployment from the operator so dashboard restarts don't disrupt
  reconciliation. **Deployment is `replicas: 1`** in v1 — the SSE
  fan-out + K8s watch + Prometheus client are singletons. HA across
  multiple backend pods would require a pubsub layer (or sticky
  sessions plus per-pod watches), which is out of scope. The pod
  also serves the static frontend bundle from the same image, so
  there is exactly one Deployment in the chart. ServiceAccount has
  cluster-wide `get/list/watch` on `migrationruns` and
  `get/list/watch` on `configmaps` scoped to the `image-mover`
  namespace via a namespaced RoleBinding. The dashboard performs
  all K8s calls under its own SA; there is no user impersonation in
  v1 because there is no user identity to impersonate (no ingress,
  no auth).
- **S3 access**: none. The summary artifact's `s3://` URL is
  rendered as an AWS-console deep-link. Users authenticate to S3
  via whatever path their browser already has (AWS SSO, console
  login). This is a deliberate v1 cut: it removes a whole IAM
  surface from the install in exchange for one extra click.
- **Auth**: **none in v1**. No ingress, no oauth2-proxy, no
  authentication header parsing. Users reach the dashboard via
  `kubectl port-forward svc/image-mover-dashboard 8080:8080`. The
  backend trusts every request and acts under its own SA. This is
  the right posture for cluster-admin operators on a dev/staging
  cluster; it's explicitly **not** safe for production exposure.
  The chart includes a one-line `kubectl port-forward` recipe in
  the NOTES.txt so the install path is unambiguous.

### 6.7 Authorization model

**v1: single trust level, dashboard-SA-only.** The dashboard's
ServiceAccount has the union of every permission any UI flow needs:

- `get/list/watch` on `migrationruns` and `migrationruns/status`
  (cluster-scoped)
- `patch` on `migrationruns` (cluster-scoped, for the pause toggle)
- `get/list/watch` on `configmaps` (namespace-scoped to
  `image-mover` via a `RoleBinding`)

Every browser request runs under this SA. There is no
`SelfSubjectAccessReview`, no per-user gating, no impersonation. Any
user who can `kubectl port-forward` to the dashboard Service can
pause any visible MigrationRun.

This is a real concession that we accept for v1 because the dev/
staging audience is cluster-admin operators who already have all
those permissions via kubectl. v2 introduces ingress + auth + the
per-user RBAC mapping (viewer / operator) that the original design
sketched.

### 6.8 Pause/unpause flow

The only mutation. Click toggles `spec.pause`:

1. UI sends `PATCH MigrationRun {"spec":{"pause":true}}` (or
   `false`).
2. Optimistic UI: phase pill flips to a transient "Pausing…" state.
3. Watch event lands within ~1s with the new phase; UI confirms.
4. On error (PATCH rejected, network), the UI rolls back the pill
   and surfaces the API error verbatim.

No bulk-pause across multiple runs in v1; that's a real footgun and
not asked for yet.

### 6.9 Empty / error states

A grumpy dashboard is worse than no dashboard. Each data source has
an explicit empty state:

| Condition | UI treatment |
| --- | --- |
| No `MigrationRun` CRs at all | Hero card with "No migrations yet" + a one-line `kubectl apply` example. Not a 404. |
| K8s watch disconnected | Yellow banner across the top: "Live connection lost — retrying." The backend's polling watch loop reconnects on its 5s tick (see `runWatchLoop` in `dashboard/backend/server.go`). |
| Prometheus unreachable | Per-tile "—" with a tooltip saying "metrics endpoint unreachable". Phase + counts (K8s-API-sourced) keep working. |
| Forbidden (dashboard SA missing a permission) | Banner: "Dashboard ServiceAccount lacks `<verb>` on `<resource>` — apply the chart's RBAC manifests." Links to the chart README. (v1 has no per-user authz, so this only fires on a misinstall.) |

### 6.10 What we keep verbatim from the mocks

- Dark theme with cyan-primary / lavender-secondary / amber-tertiary /
  coral-error palette
- Inter (body) / JetBrains Mono (code) / Geist (headlines)
- `glass-panel` card treatment with the cyan glow on hover
- "Live Connection" pill in the top app bar
- Stacked segment progress bar with shimmer on the active leading
  segment
- Phase pills: pulsing dot for Running, filled icon for terminal,
  outline + spinner for Pending/Planning, amber static for Paused
- Material Symbols icon set
- Bottom mobile nav

### 6.11 What we change from the mocks

- "New Migration" button: removed (out of read-only-plus-pause scope)
- "System Logs" aside on the runs list: removed (NG2)
- "Active Workers 842/1000" KPI tile + worker-nodes table on
  analytics: rebadged to MigrationRuns + small-multiples (NG4 +
  §6.4)
- P95 Latency unit: `s`, not `ms`
- Throttling Analysis labels: swapped (§6.4)
- "Copied X / Y" form on the runs list: dropped to "Copied X" (no
  reliable Y)
- Migration ID format: whatever the operator chose, not `MIG-####-XX`

## 7. Non-functional requirements

| Area | Requirement |
| --- | --- |
| Install footprint | One Deployment (backend serves both JSON API and static frontend), one Service, one ServiceAccount, one ClusterRole + ClusterRoleBinding, one Role + RoleBinding (configmaps in `image-mover` namespace). No Ingress. No CRD. No new datastore. |
| Resource footprint | Pod: 100m CPU / 128 MiB memory steady-state. Frontend bundle ≤ 1 MB gzipped. |
| Browser support | Latest two versions of Chrome, Firefox, Safari. No IE. |
| Offline / air-gapped | All assets self-hosted; no font CDN, no analytics, no third-party JS. |
| Replica posture | `replicas: 1` (singleton; SSE + watch can't be sharded without pubsub). Multi-replica is a v2 ask. |
| Multi-tenancy | None in v1. Single trust level; whoever can port-forward sees and controls every visible MigrationRun. |
| Observability of the dashboard itself | Dashboard exposes its own `/metrics` (request counts, watch reconnect counts, Prometheus query latency). |
| Security | Dashboard pod runs non-root, read-only root filesystem, no `hostPath` mounts. CSP header forbids `unsafe-inline` script. |
| Real-time | A phase change on a `MigrationRun` is reflected in an open browser tab within 2 seconds at p95. |
| Repo layout | Dashboard sources live in this monorepo under `dashboard/` (backend Go, frontend React). Builds emit a single OCI image consumed by the chart. No separate repo, no separate release cadence in v1. |

## 8. Success metrics

- **Adoption signal**: ≥ 1 page view per active MigrationRun during
  the v1.0 → v1.2 window. Tracked via the dashboard's own
  `dashboard_page_views_total` counter.
- **Triage signal**: median time-to-pause from `Failed` phase appearing
  to `Paused` phase confirmed (where the operator chose to pause)
  drops from "minutes (kubectl)" to "≤ 30 seconds".
- **Truthfulness signal**: zero post-launch bug reports of the form
  "the dashboard said X but kubectl says Y" for the K8s-API-sourced
  fields.
- **Self-service of the per-account question**: cutover post-mortems
  cite the per-destination-account table at least as often as they
  cite the summary artifact. Tracked qualitatively in the next two
  cutover retros.

## 9. Open questions

### 9.1 How does the dashboard query Prometheus when the operator's `/metrics` is the only scrape target?

`/metrics` is HTTPS + SAR-protected. Three options:

1. **Dashboard pod hits the operator's `/metrics` directly** with a
   bound SA token. Manageable; the dashboard becomes coupled to the
   operator service.
2. **Dashboard queries an in-cluster Prometheus / Mimir / Thanos**
   that already scrapes the operator. Standard observability path,
   but requires the cluster to have one.
3. **Dashboard exposes its own `/api/metrics` proxy** that does the
   SAR-authenticated scrape on the user's behalf. Most flexibility,
   most code.

Recommend option 2 with option 1 as a fallback: helm values pick the
mode at install time. A `prometheus.url` value, when set, switches to
PromQL queries; when empty, falls back to direct scrape.

### 9.2 Do we need a "history" view for finished runs older than Prometheus retention?

Prometheus retention is typically 15–30 days. A run finished 60 days
ago will have its CR (until the operator is GC'd) and its S3 summary
artifact, but no in-Prometheus throughput chart.

For v1 the run detail page degrades gracefully: if the time-range
query returns empty for the run's lifetime, we show the K8s-API
fields plus the per-job grid from the S3 artifact. The throughput /
latency charts simply don't render with a "metrics retention
exceeded" placeholder. Acceptable.

### 9.3 Real-time at scale

A cutover environment with 50+ active MigrationRuns produces a watch
event every few hundred milliseconds during the run. The current
design fans those out to every connected tab. At what point does the
SSE connection become the bottleneck? Probably not in v1, but worth
sizing before announcing the dashboard.

### 9.4 S3 artifact permissions — resolved

**Resolution: no S3 access in v1.** The dashboard renders
`.status.summaryArtifactURL` as an AWS-console deep-link
(`https://<region>.console.aws.amazon.com/s3/object/<bucket>?...`)
constructed client-side. The user clicks through and authenticates to
S3 via whatever path their browser already has (AWS SSO, console
login). The dashboard pod has zero AWS credentials.

This gets us most of the per-job grid value (one click to the file)
without an IAM surface. The bucket region comes from a chart values
key (`summary.region`) so the link can be region-qualified.

v2 revisits if operators ask for in-app rendering. Two paths if so:
IRSA/Pod Identity on the dashboard pod, or operator-minted pre-signed
URLs. Both are real changes; neither is needed yet.

### 9.5 What's the v2 list?

Captured here so v1 stays disciplined. Each item is a known capability
cut, with the operator-side or dashboard-side change it would require.
None are blocking for v1.

| v2 ask | Required change |
| --- | --- |
| Per-account table scoped to a single `migration_id` | Add `migration_id` Prometheus label to `image_mover_jobs_total`, `bytes_copied_total`, `throttle_total`, `rate_limited_total`. Engine change. |
| Per-destination region column | Operator publishes parsed routes in `status.routes`, OR dashboard parses the routes ConfigMap. Either is doable. |
| In-app per-job grid for **terminal** runs | Dashboard pod gets `s3:GetObject` on the summary bucket prefix, OR operator mints pre-signed URLs into `status.summaryArtifactURL`. v1 ships with a deep-link to the AWS S3 console instead. |
| In-app per-job grid for **active** runs | New operator endpoint backed by DDB (`/api/runs/<id>/jobs`), OR dashboard pod gets DDB IAM, OR dashboard tails `pods/log`. Engine + IAM change either way. |
| Live tail of per-job log lines | Dashboard reads `pods/log` for the operator pod, parses the JSON log lines for `migration_id=<id>`. No operator change, but added kubelet log buffer constraint and multi-replica edge cases (out of scope for v1). |
| Error-class breakdown panel for active runs | Add `error_class` label to `image_mover_jobs_total`. Engine change. |
| CR creation/edit/delete UI | Routes editor, secret picker, filter builder. Significant new product surface. |
| Self-service tenant view | Per-user identity, per-tenant CR scoping. Aligns with PRD 02. |
| Ingress + authentication | oauth2-proxy / ALB auth in front of the dashboard Service. Per-user identity propagated via `Impersonate-User`; SA stops being the universal identity. Required before any non-cluster-admin exposure. |
| Multi-replica backend | Pubsub layer (Redis Pub/Sub or NATS) so SSE can fan out across N pods, OR per-pod K8s watches with sticky-session ingress. Material complexity for a hobbyist-traffic dashboard. |

## 10. Milestones

No "D0 engine prerequisites" milestone — v1 is a pure dashboard
project; the operator is unchanged.

| Milestone | Scope |
| --- | --- |
| D1 — Backend skeleton (1 wk) | Go HTTP server in `dashboard/backend/` with K8s client (watch + patch under dashboard SA) and Prometheus client. SSE handler for runs list. Helm chart skeleton (Deployment `replicas: 1` + ClusterIP Service + ServiceAccount + ClusterRole + namespaced Role for configmaps). No AWS SDK, no auth, no Ingress. NOTES.txt prints the `kubectl port-forward` command. |
| D2 — Frontend skeleton (1 wk) | React + Tailwind project in `dashboard/frontend/` with the color tokens from the mocks. Top app bar, nav, mobile nav, empty states. Wired to the backend's `/api/migrationruns`. Build output served by the backend pod's static handler. |
| D3 — Runs list page (1 wk) | Bento KPI strip + table with phase pills + stacked progress bar + pause toggle. Live K8s watch via SSE; Prometheus polling for KPI tiles + throughput column. |
| D4 — Run detail page (1.5 wk) | Header strip (with S3-console deep-link) + conditions + spec summary + per-account table (operator-wide scope; per-run is v2) + referrers panel + run-scoped charts + failed-jobs pointer panel. No artifact fetching. |
| D5 — Analytics page (1 wk) | Time-window selector, KPI strip with sparklines, four-chart grid (with corrected labels), active-runs small-multiples. |
| D6 — Polish + air-gap (0.5 wk) | Misinstall banner (dashboard SA missing a permission), CSP headers, font self-hosting, smoke test in an air-gapped cluster. **Auth + ingress + per-user RBAC are explicitly v2.** |
| D7 — Helm chart hardening + docs (0.5 wk) | Values reference (`prometheus.url`, `summary.region`, `replicaCount`), USER_GUIDE section with the `kubectl port-forward` recipe, screenshot the three pages, ship `image-mover-dashboard:0.1.0`. |
| D8 — Internal dogfood + cutover (1 wk) | Run alongside the next staging cutover. Collect feedback. Cut v0.2 with the top three asks. |

Total: ~6.5 weeks of focused work. Comparable to a milestone in the
bulk PRD.

## 11. Architecture rationale

### 11.1 Why the per-account table is the centerpiece

A generic K8s dashboard already shows phase, conditions, and totals.
What it does *not* show is the per-account breakdown — because
generic dashboards don't know about ECR's per-account quotas, AWS
accounts as a primary axis of failure, or the relationship between
`throttle_total` and `rate_limited_total`. Every other panel on the
run detail page exists in some form in `kubectl describe`, the bulk
CLI, or a Prometheus query. The per-account table is the one panel
that requires bespoke joins of K8s data + Prometheus data and would
take a savvy operator several minutes to build by hand. That's the
product.

### 11.2 Why read-only-plus-pause, not full CRUD

Routes ConfigMaps and source-creds Secrets are inputs to a
MigrationRun. Building an editor for them is a real product —
schema validation, secret-handling UX, route-pattern visualization.
That's a separate project. v1's job is *visibility*, and adding a
second mutation flow doubles the RBAC surface for marginal value.

### 11.3 Why no AWS access in v1

The dashboard pod has zero AWS credentials in v1: no DynamoDB, no
S3, no Pod Identity association at all. This is a deliberate
posture, not an oversight.

Reaching into DDB or S3 from the dashboard would mean a second IAM
path (dashboard pod → Pod Identity → AssumeRole) and would tie the
dashboard's release cadence to changes in the engine's state schema
or the artifact's JSON shape. We get most of what those data sources
would give us for free, via what's already in the cluster:

- **Aggregate progress**: K8s API + Prometheus answer "is the run
  progressing?" and "which account is throttled?" without per-row
  data.
- **Per-job detail for terminal runs**: the operator already
  uploads a CSV+JSON summary artifact to S3 and writes the URL into
  `.status.summaryArtifactURL`. The dashboard renders this as a
  deep-link to the AWS S3 console; the user authenticates via their
  browser's existing AWS session. One click instead of an IAM role.

The capability gap is "live per-job feed for an active run." That's
real — operators triaging a 5,000-image cutover sometimes want to
see *which* job just failed without waiting for the run to finish.
v2 closes that gap. Three plausible paths, each with a real cost:

| Path | Cost |
| --- | --- |
| DDB IAM on the dashboard pod | New AWS auth surface, schema coupling |
| Operator-side `/api/runs/<id>/jobs` endpoint | Operator change |
| Stream the existing per-job log lines (`emitJobLog`) from the operator pod via `pods/log` | Multi-replica + log-buffer-size complications, dashboard now needs `pods/log` permission |

v1 ships without any of them. The S3 deep-link is the bridge.

### 11.4 Why not embed in the operator pod

Tempting — one container, one release. But:

- Dashboard restarts (e.g. after a UI bugfix) would briefly disrupt
  the reconciler.
- The operator pod's metrics endpoint is already SAR-protected; the
  dashboard would reach `/metrics` via localhost and bypass auth,
  which is a different posture from how external scrapers work.
- The release cadence of a fast-moving UI is different from the
  slower, safety-critical release cadence of the controller.
  Decoupling them lets each move at its own pace.
- A v2 multi-replica frontend (once we add a pubsub layer) doesn't
  need to revisit operator topology.

The minor cost of "two Deployments instead of one" is the right
trade-off.
