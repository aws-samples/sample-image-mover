# image-mover-dashboard (Helm chart)

Deploys the web UI for image-mover (PRD `docs/06-prd-dashboard.md`).
Read-only view of MigrationRun CRs, Prometheus metrics, scale-out
worker fleet, and live job-state heatmap, plus a single mutating
control: pause/unpause.

## Security posture (read this first)

This v1 chart **deploys with no authentication and no Ingress**. The
intended access path is `kubectl port-forward` from a cluster-admin
operator's laptop. Every browser request runs under the dashboard's
ServiceAccount; whoever can port-forward can pause any visible
MigrationRun.

This is appropriate for dev and staging clusters where the audience
is cluster-admins who already have those permissions via kubectl.
**It is not safe to expose via Ingress or LoadBalancer without first
adding authentication.** That gate ships in v2 (PRD §9.5).

## Build the dashboard image

The chart's default `image.repository`
(`ghcr.io/jicowan/image-mover-dashboard`) is a placeholder.

**Recommended path: ECR via `buildx` (build + push in one step).**

```sh
# From the repo root. Defaults match the operator: account
# 820537372947, region us-east-2, repo image-mover-dashboard,
# tag v$(appVersion) from Chart.yaml. Override via:
#   ECR_ACCOUNT=… ECR_REGION=… DASHBOARD_ECR_REPO=… DASHBOARD_ECR_TAG=…
make dashboard-docker-buildx-ecr
```

The target authenticates Docker to ECR, creates the repo if
missing, then runs `docker buildx build --push` for `linux/amd64`.
On success it prints the `--set image.repository=...` line for the
install step below. The chart's `appVersion` flows through the
build via `-ldflags`, so `/api/config` reports the matching version.

**Local-only path (skip the push):**

```sh
make dashboard-docker-build DASHBOARD_IMG=image-mover-dashboard:dev
```

## Install

```sh
helm install image-mover-dashboard deploy/helm/image-mover-dashboard \
  -n image-mover-dashboard --create-namespace \
  --set image.repository=$REG/image-mover-dashboard \
  --set image.tag=v0.3.3 \
  --set prometheus.url=http://prometheus-server.prometheus.svc:80 \
  --set summary.region=us-east-2
```

`jobsAPI.url` defaults to the in-cluster operator Service URL
(`http://image-mover-operator.image-mover.svc.cluster.local:8082`).
Override only when the operator chart was installed in a different
namespace, or when `controller.jobsAPI.enabled=false` was set on the
operator chart and the heatmap should render its "not configured"
placeholder.

Then port-forward:

```sh
kubectl -n image-mover-dashboard port-forward \
  svc/image-mover-dashboard 8080:8080
```

Open `http://localhost:8080/` in a browser.

The chart's `NOTES.txt` prints the same recipe after install.

## Values reference

| Key | Default | Purpose |
| --- | --- | --- |
| `image.repository` | `ghcr.io/jicowan/image-mover-dashboard` | Container image. Override with your registry. |
| `image.tag` | `""` (uses `appVersion`) | Image tag. Empty falls back to the chart's `appVersion` (see `Chart.yaml`). Dev builds push descriptive tags (e.g. `v0.3.14-cumulative`) set via `--set image.tag=`. |
| `image.pullPolicy` | `IfNotPresent` | Standard pull policy. |
| `replicaCount` | `1` | **Singleton in v1.** SSE hub + K8s watch + Prometheus client are not shardable without a pubsub layer. Don't raise without reading PRD §6.6. |
| `configMapNamespace` | `image-mover` | Namespace where MigrationRun CRs reference their routes ConfigMap and where the operator runs. The chart's namespaced Role grants read on configmaps + read on apps/deployments (for the pre-flight tile) + read on pods + read on batch/v1 jobs (for the worker fleet panel) **only here**. |
| `prometheus.url` | `""` | In-cluster Prometheus URL. Empty disables the metrics passthrough; the UI degrades to K8s-API-only (no charts, no per-account table, no throughput). Recommended: `http://prometheus-server.prometheus.svc:80`. |
| `summary.region` | `""` | AWS region of the operator's S3 summary bucket. Used client-side to build region-qualified S3-console deep-links. Empty falls back to a region-less link (AWS auto-redirects). |
| `jobsAPI.url` | `http://image-mover-operator.image-mover.svc.cluster.local:8082` | Base URL of the operator's read-only jobs API (PRD `docs/04-prd-scale-out.md` §6.11). The dashboard proxies through this URL for the per-run job-state heatmap on the run detail page. Empty disables the heatmap (panel renders an explanatory note). |
| `staticDir` | `/static` | Path inside the container to the built SPA bundle. The image bakes the bundle at `/static`; override only if mounting a different version via a volume. |
| `service.type` | `ClusterIP` | Service type. `LoadBalancer`/`NodePort` are not supported in v1 (no auth). |
| `service.port` | `8080` | Service + container port. |
| `resources.requests.cpu` | `50m` | |
| `resources.requests.memory` | `64Mi` | |
| `resources.limits.cpu` | `200m` | |
| `resources.limits.memory` | `256Mi` | |
| `podSecurityContext` | non-root, RuntimeDefault seccomp | PRD §7 NFR. |
| `securityContext` | drop ALL caps, read-only root FS | PRD §7 NFR. |
| `serviceAccount.create` | `true` | Whether to create the SA. |
| `serviceAccount.name` | `""` | Override the SA name. |
| `rbac.create` | `true` | Whether to create the ClusterRole/Binding + namespaced Role/Binding. Disable only if you manage RBAC out-of-band. |
| `nodeSelector` / `tolerations` / `affinity` | `{}` / `[]` / `{}` | Standard scheduling controls. |

## Upgrade

```sh
helm upgrade image-mover-dashboard deploy/helm/image-mover-dashboard \
  -n image-mover-dashboard \
  --set image.tag=0.1.1 \
  ...other --set flags as before...
```

The chart has no schema migrations or pre-upgrade hooks. A rolling
upgrade briefly disconnects every active SSE client (the singleton
backend pod restarts); browsers reconnect within a few seconds.

## Uninstall

```sh
helm uninstall image-mover-dashboard -n image-mover-dashboard
```

The chart owns no PVCs and writes no durable state, so uninstall
is a clean wipe. The MigrationRun CRs and the operator's state in
DynamoDB / S3 are unaffected.

## Known limitations

These are deliberate scope cuts; PRD `docs/06-prd-dashboard.md`
§9.5 has the full list with future paths.

- **No authentication.** See "Security posture" above.
- **Single replica.** SSE/watch can't shard without a pubsub layer.
- **No per-`migration_id` Prometheus label on per-account counters.**
  The per-account table and analytics charts show operator-wide
  aggregates. Per-worker throughput on the run detail page does
  scope by `migration_id` (workers emit it as a series label via
  Pushgateway).
- **Job heatmap caps at 5,000 cells.** Larger runs degrade to
  summary counts. A top-N filter for very large migrations is on
  the roadmap.
- **No multi-cluster aggregation.** One dashboard instance per
  cluster.

The dashboard's per-job heatmap reads DynamoDB via a read-only
proxy through the operator (`internal/jobsapi`), so the dashboard
pod itself still has zero AWS credentials.
