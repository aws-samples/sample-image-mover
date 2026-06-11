output "operator_role_arn" {
  description = "IAM role ARN for the operator pod. Wire this to the EKS Pod Identity association (or IRSA annotation if you skip the optional pod_identity block)."
  value       = aws_iam_role.operator.arn
}

output "operator_role_name" {
  description = "IAM role name (matches var.operator_role_name)."
  value       = aws_iam_role.operator.name
}

output "state_table_name" {
  description = "DynamoDB table name for engine state. Pass to the helm chart as controller.stateTable."
  value       = aws_dynamodb_table.state.name
}

output "state_table_arn" {
  description = "DynamoDB table ARN, exposed for cross-stack consumers (e.g. the self-service product)."
  value       = aws_dynamodb_table.state.arn
}

output "summary_bucket_name" {
  description = "S3 bucket name for end-of-run summary artifacts. Pass to the helm chart as controller.summaryBucket. Empty when summary_bucket_name was not set."
  value       = length(aws_s3_bucket.summary) > 0 ? aws_s3_bucket.summary[0].bucket : ""
}

output "summary_bucket_arn" {
  description = "S3 bucket ARN. Empty when no bucket was created."
  value       = length(aws_s3_bucket.summary) > 0 ? aws_s3_bucket.summary[0].arn : ""
}

output "destination_role_name" {
  description = "Name of the per-account image-mover role the operator expects in every destination account. Pass to the helm chart as controller.ecrRoleName."
  value       = var.destination_role_name
}

output "helm_values" {
  description = "Drop-in helm values block for image-mover-operator. Render with `terraform output -raw helm_values > values.tf.yaml` and pass to `helm install -f`."
  # The serviceAccount.annotations block intentionally only carries the IRSA
  # role-arn annotation when var.pod_identity is null. When Pod Identity is
  # wired (the recommended path), the annotation is omitted: the SDK would
  # otherwise see both Pod Identity creds AND an IRSA hint and the latter is
  # the source of confusing "InvalidIdentityToken / No OpenIDConnect provider
  # found" errors when the cluster has no IAM OIDC provider configured.
  value = yamlencode({
    image = {
      # Caller still picks the image tag — leave blank so the chart's default
      # (.Chart.appVersion) wins unless explicitly overridden.
    }
    controller = {
      ecrRoleName   = var.destination_role_name
      stateBackend  = "dynamodb"
      stateTable    = aws_dynamodb_table.state.name
      summaryBucket = length(aws_s3_bucket.summary) > 0 ? aws_s3_bucket.summary[0].bucket : ""
    }
    serviceAccount = merge(
      { create = true },
      var.pod_identity == null ? {
        annotations = {
          "eks.amazonaws.com/role-arn" = aws_iam_role.operator.arn
        }
      } : {},
    )
  })
}
