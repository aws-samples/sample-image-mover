# distribution-source (Terraform module)

Provisions the AWS resources the [distribution Helm chart](../../../helm/distribution/)
needs when running with `storage.backend = s3`:

- **S3 bucket** with public access blocked, SSE-S3, and a lifecycle rule that
  aborts incomplete multipart uploads after N days (default 7) so failed
  pushes don't accumulate cost.
- **IAM role** with the exact bucket and object permissions the Distribution
  S3 driver requires (`s3:ListBucket`, `s3:ListBucketMultipartUploads`,
  `s3:GetBucketLocation` on the bucket; `s3:PutObject`, `s3:GetObject`,
  `s3:DeleteObject`, `s3:ListMultipartUploadParts`, `s3:AbortMultipartUpload`
  on objects).
- **Optional EKS Pod Identity association** so the chart's ServiceAccount
  picks up the role automatically.

## Usage

```hcl
module "distribution_source" {
  source = "../../modules/distribution-source"

  bucket_name = "platform-distribution-registry-DEV-12345"

  # Optional Pod Identity wiring. Comment out to use IRSA via the chart's
  # serviceAccount.annotations instead.
  pod_identity = {
    cluster_name         = "platform-staging"
    namespace            = "registry"
    service_account_name = "distribution"
  }

  tags = {
    Project = "image-mover"
    Owner   = "platform-team"
  }
}
```

## Outputs you'll wire to Helm

| Terraform output | Helm value | Notes |
| --- | --- | --- |
| `bucket_name` | `storage.s3.bucket` | |
| `bucket_region` | `storage.s3.region` | |
| `role_arn` | `serviceAccount.annotations.eks\.amazonaws\.com/role-arn` | IRSA fallback. Skip if `pod_identity` is set. |

The `helm_values` output renders all three into a ready-to-feed YAML block:

```sh
terraform output -raw helm_values > /tmp/distribution-values.yaml
helm install distribution ../../../helm/distribution \
  -n registry --create-namespace \
  -f /tmp/distribution-values.yaml \
  --set auth.htpasswd.createSecret=true \
  --set 'auth.htpasswd.entries=alice:$2y$05$...' \
  --set ingress.enabled=true \
  --set 'ingress.tls[0].secretName=registry-tls' \
  --set 'ingress.tls[0].hosts[0]=registry.example.com' \
  --set 'ingress.hosts[0].host=registry.example.com' \
  --set 'ingress.hosts[0].paths[0].path=/' \
  --set 'ingress.hosts[0].paths[0].pathType=Prefix'
```

## Notes

- **Versioning is intentionally off.** Distribution rewrites manifest tags
  frequently; versioning would accumulate object versions for every retag
  with no operational benefit. Operators who need point-in-time recovery
  should enable it explicitly via a follow-on `aws_s3_bucket_versioning`
  resource and import their existing bucket.
- **No `force_destroy` by default.** Set `bucket_force_destroy = true` only
  in dev — `terraform destroy` will silently delete every object otherwise.
- **No bucket policy changes.** The role's permissions are granted via an
  IAM role-policy, not a bucket policy. If the bucket lives in a different
  AWS account from the cluster, add a separate `aws_s3_bucket_policy`
  alongside this module.
