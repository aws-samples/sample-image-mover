# distribution (Helm chart)

Deploys the upstream [CNCF Distribution registry](https://github.com/distribution/distribution)
(`registry:3`) configured for S3 storage. Used as the migration **source** for
image-mover smoke tests.

This chart is intentionally narrow — S3-backed storage only, htpasswd or no
auth, optional ingress. Production registry deployments need things this
chart doesn't ship: redis cache for multi-replica, token-server auth, custom
storage middleware, etc.

## Install

The recommended path pairs the chart with the
[`distribution-source`](../../terraform/modules/distribution-source/) Terraform
module, which provisions the S3 bucket and IAM role:

```sh
cd ../../terraform/modules/distribution-source
# Render values from the module after `terraform apply`:
terraform output -raw helm_values > /tmp/distribution-values.yaml

helm install distribution ../../../helm/distribution \
  -n registry --create-namespace \
  -f /tmp/distribution-values.yaml \
  --set auth.htpasswd.createSecret=true \
  --set 'auth.htpasswd.entries=alice:$2y$05$...REPLACE_WITH_BCRYPT...' \
  --set ingress.enabled=true \
  --set 'ingress.hosts[0].host=registry.example.com' \
  --set 'ingress.hosts[0].paths[0].path=/' \
  --set 'ingress.hosts[0].paths[0].pathType=Prefix' \
  --set 'ingress.tls[0].hosts[0]=registry.example.com' \
  --set 'ingress.tls[0].secretName=registry-tls'
```

## Generating htpasswd entries

```sh
htpasswd -Bbn alice s3cret      # prints "alice:$2y$05$..."
```

Paste the printed line into `auth.htpasswd.entries` (one per line). The chart
mounts the result at `/auth/htpasswd` and points Distribution at it via
`REGISTRY_AUTH_HTPASSWD_PATH`.

## Auth options

| `auth.type` | Behavior |
| --- | --- |
| `htpasswd` | Basic auth via the htpasswd file. **Requires TLS.** The chart fails to render if `ingress.enabled=true && ingress.tls != []` is missing — bypass with `skipAuthTLSCheck=true` if your TLS terminates outside the chart's view. |
| `none` | No auth. Useful for in-cluster smoke tests where the registry is unreachable from outside. |

Token auth (the OAuth-style flow needed by the self-service product) is not
yet supported by this chart. The bulk-operator code path uses static credentials
end-to-end, so htpasswd is sufficient for the operator's smoke test.

## Storage options

Only `storage.backend = s3` is supported. Required values:

- `storage.s3.region` — AWS region of the bucket.
- `storage.s3.bucket` — bucket name (must already exist; provision via the
  Terraform module).

Auth to S3 follows the AWS SDK chain. With `serviceAccount.annotations` set
to a `eks.amazonaws.com/role-arn`, IRSA injects credentials into the pod;
with an EKS Pod Identity association in place (created by the Terraform
module's `pod_identity` block), credentials arrive over the Pod Identity
agent. Static AWS credentials via a Secret are also supported through
`storage.s3.credentialsSecretName`, but that path defeats the IAM-only
posture and is only there for non-EKS clusters.

Two storage toggles matter for the smoke/dashboard workflow:

- **`storage.delete.enabled`** (`REGISTRY_STORAGE_DELETE_ENABLED`) — off by
  default; Distribution refuses `DELETE` calls until set. `make smoke-cleanup
  WIPE_SOURCE=1` needs this to actually remove source manifests.
- **`storage.redirect.disable`** (`REGISTRY_STORAGE_REDIRECT_DISABLE`) — off by
  default. By default Distribution serves blobs via a 307 redirect to a
  presigned S3 URL, which a browser UI (see Registry UI below) can't follow
  cross-origin (S3 sends no CORS headers). Set `true` to make the registry
  proxy blob bytes itself — required when fronting with `registryUI`.

## Registry UI (joxit)

`registryUI.enabled=true` deploys [`joxit/docker-registry-ui`](https://github.com/Joxit/docker-registry-ui)
as a sibling pod that proxies `/v2` to the registry Service via its built-in
nginx (single origin → no CORS, and the browser's basic-auth prompt covers
both the UI and the API). Notes:

- Requires `storage.redirect.disable=true` so blob fetches don't bounce to S3.
- The joxit entrypoint sed-edits root-owned files at start, so the UI pod runs
  with a relaxed security context (`runAsUser: 0`, no `readOnlyRootFilesystem`);
  the registry pod keeps its hardened context.
- Optional `registryUI.ingress` exposes it; otherwise port-forward
  `svc/<release>-ui:80` and open `/`.

## Lint and render locally

From the repo root:

```sh
make helm-lint-distribution
make helm-template-distribution
```

## Health checks

- **Liveness:** HTTP `GET /` returns 200 always (per upstream guidance).
- **Readiness:** TCP probe on the http port. Avoids needing an htpasswd-aware
  probe path; if the listener is up the registry is reachable.

## Values

See [`values.yaml`](./values.yaml) for the full surface. Most-overridden:

| Key | Default | Notes |
| --- | --- | --- |
| `image.tag` | `"3"` | Distribution v3.x |
| `replicaCount` | `1` | Bump only after wiring redis (not in this chart). |
| `storage.s3.region` | `""` | Required. |
| `storage.s3.bucket` | `""` | Required. |
| `storage.s3.chunkSize` | `16777216` | 16 MiB; tweak up for fast networks. |
| `storage.delete.enabled` | `false` | Allow `DELETE` of manifests (needed by `smoke-cleanup WIPE_SOURCE=1`). |
| `storage.redirect.disable` | `false` | Proxy blobs through the registry instead of 307-redirecting to S3 (required for the browser UI). |
| `registryUI.enabled` | `false` | Deploy joxit/docker-registry-ui as a sibling pod (needs `storage.redirect.disable=true`). |
| `auth.type` | `htpasswd` | `htpasswd` or `none`. |
| `auth.htpasswd.entries` | `""` | One bcrypt line per user. |
| `ingress.enabled` | `false` | TLS required when `auth.type=htpasswd`. |
| `serviceAccount.annotations` | `{}` | Add the IRSA role-arn annotation here. |
