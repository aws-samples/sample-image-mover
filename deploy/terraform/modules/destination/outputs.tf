output "role_arn" {
  description = "ARN of the per-account image-mover role. Add this to the operator module's destination_account_ids/inferred AssumeRole grants out-of-band if you provisioned the operator first."
  value       = aws_iam_role.this.arn
}

output "role_name" {
  description = "Role name (matches var.role_name)."
  value       = aws_iam_role.this.name
}
