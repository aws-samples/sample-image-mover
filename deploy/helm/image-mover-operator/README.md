# image-mover-operator (Helm chart)

Deploys the controller for the image-mover bulk migration product. The
controller reconciles `MigrationRun` CRs and copies container images from a
Distribution registry to multi-account Amazon ECR.

For end-to-end smoke tests you'll also want a Distribution registry running
in-cluster as the migration source — see the sibling
[`distribution`](../distribution/) chart.

## Build the operator image

The chart's default `image.repository` (`ghcr.io/jicowan/image-mover-operator`)
is a placeholder — your cluster won't be able to pull it. Build a single-arch
linux/amd64 image and push it to a private ECR repo first:

```sh
# From the repo root. Defaults: account 820537372947, region us-east-2,
# repo image-mover-operator, tag v0.4.0. Override ECR_ACCOUNT / ECR_REGION /
# ECR_REPO / ECR_TAG / ECR_PLATFORM at the command line as needed.
make docker-buildx-ecr
```

The target authenticates Docker to ECR, creates the repo if missing, then
runs `docker buildx build --push` for `linux/amd64` only. The image bakes
both binaries — `/manager` (default ENTRYPOINT) and `/worker` (the
scale-out worker invoked by the K8s Job pod template the reconciler
creates). One image, one tag, both lifecycles. On success the target
prints the `--set image.repository=...` line for the install step below.

## Install

The recommended path is to derive values from the [Terraform
blueprint](../../terraform/) so the chart, IAM, and AWS resources stay in sync:

```sh
cd ../../terraform/examples/single-account
terraform output -raw helm_values > /tmp/values.yaml

helm install image-mover-operator ../../../helm/image-mover-operator \
  -n image-mover --create-namespace \
  -f /tmp/values.yaml \
  --set image.repository=820537372947.dkr.ecr.us-east-2.amazonaws.com/image-mover-operator \
  --set image.tag=v0.4.0
```

`terraform output helm_install_hint` from that same directory prints a
self-contained `helm install` command pre-filled with the stack's outputs,
which is handy for ad-hoc smoke deploys.

If you provision IAM and AWS resources by some other means, the explicit form is:

```sh
helm install image-mover-operator deploy/helm/image-mover-operator \
  --namespace image-mover --create-namespace \
  --set image.repository=820537372947.dkr.ecr.us-east-2.amazonaws.com/image-mover-operator \
  --set image.tag=v0.4.0 \
  --set controller.stateTable=image-mover-state \
  --set controller.summaryBucket=platform-image-mover-summaries \
  --set 'serviceAccount.annotations.eks\.amazonaws\.com/role-arn=arn:aws:iam::123456789012:role/image-mover-operator'
```

> **Cluster pull permissions:** when the cluster lives in the same account
> as the ECR repo (`820537372947` here), the default node IAM role usually
> carries `AmazonEC2ContainerRegistryReadOnly` and pulls work out of the
> box. For cross-account pulls, attach a repo policy on the ECR repo that
> grants the cluster's node role `ecr:BatchGetImage` +
> `ecr:GetDownloadUrlForLayer` access.

The chart is **not** responsible for:

- Creating the per-account `image-mover` IAM role in destination accounts —
  use [`deploy/terraform/modules/destination/`](../../terraform/modules/destination/)
  or your existing platform Terraform.
- Creating the EKS Pod Identity association — pass `pod_identity = { ... }`
  into the operator Terraform module, or use IRSA via the chart's
  `serviceAccount.annotations`.
- Creating the source-creds Secret or routes ConfigMap referenced by each
  MigrationRun — operators provision those per their secrets workflow. A
  ready-to-edit example lives in
  [`config/samples/`](../../../config/samples/) (`source-creds-secret.yaml`,
  `routes-configmap.yaml`, plus a working `MigrationRun` CR that ties them
  together). Apply with `kubectl apply -k config/samples/` after editing the
  password placeholder.

## Lint and render locally

From the repo root:

```sh
make helm-lint        # helm lint
make helm-template    # render with default values to stdout
```

## Test (post-install)

```sh
helm test image-mover-operator -n image-mover
```

The bundled test pod runs `kubectl get crd` and `kubectl get sa` to confirm
the chart installed cleanly.

## Behaviors worth knowing

- **Referrer-shaped tags are skipped by default.** The planner ignores tags
  that look like cosign/OCI 1.1 referrer artifacts: `sha256-<hex>` (the
  OCI 1.1 fallback index) and `sha256-<hex>.{sig,sbom,att}` (legacy cosign
  suffixes). These are side-channel storage for signatures, SBOMs, and
  attestations — the engine discovers and migrates them automatically as
  children of their parent image. Without this skip, the planner would
  treat them as top-level images and you'd see `referrers_found=0` on the
  parent because the referrers were already migrated as their own jobs
  (under the wrong relationship). Set `spec.includeReferrerTags: true` on
  the MigrationRun to disable the skip — rarely the right answer.

- **Referrer copying is on by default.** Set `spec.disableReferrers: true`
  to skip discovery and copy of signatures/SBOMs/attestations entirely.
  Only useful for debugging or when stripping signatures is intentional.

- **Pause is the only mutable spec field.** Everything else (filters,
  routes, concurrency) is captured at creation. To change them, delete and
  recreate the CR — the engine's idempotency check skips already-migrated
  jobs.

- **Scale-out execution mode** (PRD
  [`docs/04-prd-scale-out.md`](../../../docs/04-prd-scale-out.md)).
  `controller.executionMode=scaleout` makes the reconciler create a
  `batch/v1` Job + N worker pods per `MigrationRun` (one pod per
  `spec.concurrency.workers`). The chart still defaults to `in-pod` —
  the PRD's S6 milestone (default flip) is gated on a 50,000-image
  staging migration. Set `controller.executionMode=scaleout`
  explicitly until then. Workers claim jobs via DynamoDB conditional
  writes — set `controller.stateBackend=dynamodb` (also the default).
  Workers push metrics to `controller.scaleout.pushgatewayURL`; if empty,
  worker-side metrics are not scraped (engine still records them to the
  worker pod's local /metrics, but workers exit before Prometheus
  discovers them, so leave the URL set in production). Hard pod
  anti-affinity on `kubernetes.io/hostname` is enforced — the cluster
  must be able to schedule N workers on N distinct nodes (PRD §6.10: two
  workers on the same node share the NIC and give zero scale-out). EKS
  Auto Mode / Karpenter scales nodes automatically to satisfy this.

- **Jobs API for the dashboard heatmap.**
  `controller.jobsAPI.enabled=true` (default) stands up a read-only HTTP
  server on the operator pod at `:8082` and a matching ClusterIP
  Service named after the operator. The dashboard polls it for the
  per-run job-state heatmap (PRD §6.11). Disable for air-gapped installs
  without the dashboard.

## Values

See [`values.yaml`](./values.yaml) for the full surface; the most common
overrides:

| Key | Description | Default |
| --- | --- | --- |
| `image.repository` | Operator image | `ghcr.io/jicowan/image-mover-operator` |
| `image.tag` | Operator image tag | `.Chart.appVersion` |
| `controller.ecrRoleName` | Per-account IAM role name to AssumeRole into | `image-mover` |
| `controller.workers` | Engine worker pool size | `32` |
| `controller.stateBackend` | `memory` or `dynamodb` | `dynamodb` |
| `controller.stateTable` | DynamoDB table name | `image-mover-state` |
| `controller.summaryBucket` | S3 bucket for end-of-run artifacts; empty disables | `""` |
| `controller.executionMode` | `in-pod` or `scaleout` (PRD docs/04-prd-scale-out.md) | `in-pod` |
| `controller.scaleout.workerImage` | Worker pod image; defaults to operator image | `""` |
| `controller.scaleout.runNamespace` | Namespace for per-run Jobs/ConfigMaps | release namespace |
| `controller.scaleout.pushgatewayURL` | Prometheus Pushgateway base URL for worker metrics | `""` |
| `controller.scaleout.workerResources.requests.cpu` | Per-worker CPU request | `"500m"` |
| `controller.scaleout.workerResources.requests.memory` | Per-worker memory request | `"256Mi"` |
| `controller.scaleout.workerResources.limits.cpu` | Per-worker CPU limit | `"2"` |
| `controller.scaleout.workerResources.limits.memory` | Per-worker memory limit. **Bump to 2Gi or higher when copying images with layers ≥1 GiB** — see USER_GUIDE.md. | `"1Gi"` |
| `controller.jobsAPI.enabled` | Stand up the dashboard's read-only jobs API on the operator pod | `true` |
| `controller.jobsAPI.port` | Port for the jobs API container + Service | `8082` |
| `metricsService.enabled` | Expose `/metrics` over HTTPS | `true` |
| `serviceMonitor.enabled` | Create a Prometheus operator ServiceMonitor | `false` |

The Terraform `helm_values` output renders these into a ready-to-feed YAML
block that pairs with `helm install -f`.
