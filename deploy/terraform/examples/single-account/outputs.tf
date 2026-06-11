output "operator_role_arn" {
  description = "Operator pod's IAM role ARN. Use this in IRSA annotations or in the EKS Pod Identity association."
  value       = module.operator.operator_role_arn
}

output "destination_role_arn" {
  description = "Destination-account role ARN. The operator AssumeRoles into this when reaching ECR."
  value       = module.destination.role_arn
}

output "state_table_name" {
  description = "Pass to the helm chart as controller.stateTable."
  value       = module.operator.state_table_name
}

output "summary_bucket_name" {
  description = "Pass to the helm chart as controller.summaryBucket."
  value       = module.operator.summary_bucket_name
}

output "destination_role_name" {
  description = "Pass to the helm chart as controller.ecrRoleName (the role name is the same in every destination account by design)."
  value       = module.destination.role_name
}

output "helm_values" {
  description = <<-EOT
    Pre-rendered helm values block. Use:

      terraform output -raw helm_values > /tmp/values.yaml
      helm install image-mover-operator deploy/helm/image-mover-operator \
        -n image-mover --create-namespace \
        -f /tmp/values.yaml \
        --set image.tag=v0.1.0
  EOT
  value       = module.operator.helm_values
}

output "helm_install_hint" {
  description = "Copy-paste-able helm install command tailored to this stack's outputs."
  value = format(
    "helm install image-mover-operator deploy/helm/image-mover-operator \\\n  -n image-mover --create-namespace \\\n  --set image.tag=<your-tag> \\\n  --set controller.stateTable=%s \\\n  --set controller.summaryBucket=%s \\\n  --set controller.ecrRoleName=%s \\\n  --set 'serviceAccount.annotations.eks\\.amazonaws\\.com/role-arn=%s'",
    module.operator.state_table_name,
    module.operator.summary_bucket_name,
    module.destination.role_name,
    module.operator.operator_role_arn,
  )
}
