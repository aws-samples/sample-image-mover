output "bucket_name" {
  description = "S3 bucket name. Pass to the chart as storage.s3.bucket."
  value       = aws_s3_bucket.registry.bucket
}

output "bucket_arn" {
  description = "S3 bucket ARN."
  value       = aws_s3_bucket.registry.arn
}

output "bucket_region" {
  description = "Region the bucket lives in. Pass to the chart as storage.s3.region."
  value       = data.aws_region.current.id
}

output "role_arn" {
  description = "IAM role ARN for the Distribution pod. Wire to the chart's serviceAccount.annotations (IRSA) or use the optional pod_identity block to create the association in Terraform."
  value       = aws_iam_role.registry.arn
}

output "role_name" {
  description = "IAM role name."
  value       = aws_iam_role.registry.name
}

output "helm_values" {
  description = "Drop-in helm values block for the distribution chart. Render with `terraform output -raw helm_values > /tmp/values.yaml`."
  # Same pattern as the operator module: only emit the IRSA role-arn
  # annotation when var.pod_identity is null. With Pod Identity wired the
  # SDK gets credentials via the agent and the IRSA annotation is at best
  # ignored, at worst sends the SDK down a WebIdentity path that fails when
  # no IAM OIDC provider exists for the cluster.
  value = yamlencode({
    storage = {
      backend = "s3"
      s3 = {
        bucket = aws_s3_bucket.registry.bucket
        region = data.aws_region.current.id
      }
    }
    serviceAccount = merge(
      { create = true },
      var.pod_identity == null ? {
        annotations = {
          "eks.amazonaws.com/role-arn" = aws_iam_role.registry.arn
        }
      } : {},
    )
  })
}
