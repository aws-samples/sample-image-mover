output "bucket_name" {
  description = "S3 bucket name. Pass to the chart as storage.s3.bucket."
  value       = module.distribution_source.bucket_name
}

output "bucket_region" {
  description = "Region the bucket lives in. Pass to the chart as storage.s3.region."
  value       = module.distribution_source.bucket_region
}

output "role_arn" {
  description = "IAM role ARN for the Distribution pod. Wire to the chart's serviceAccount.annotations (IRSA) or use the optional pod_identity block to create the association in Terraform."
  value       = module.distribution_source.role_arn
}

output "helm_values" {
  description = "Drop-in helm values block for the distribution chart. Render with `terraform output -raw helm_values > /tmp/distribution-values.yaml`."
  value       = module.distribution_source.helm_values
}
