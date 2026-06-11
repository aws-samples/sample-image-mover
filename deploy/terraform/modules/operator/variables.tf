variable "name_prefix" {
  description = "Prefix used in resource names (e.g. 'image-mover'). Keeps the operator's resources easily identifiable."
  type        = string
  default     = "image-mover"
}

variable "tags" {
  description = "Tags applied to every resource."
  type        = map(string)
  default     = {}
}

# DynamoDB ----------------------------------------------------------------

variable "state_table_name" {
  description = "Name of the DynamoDB table used as the engine state store."
  type        = string
  default     = "image-mover-state"
}

variable "state_table_billing_mode" {
  description = "DynamoDB billing mode. PAY_PER_REQUEST is the right default for bursty bulk runs; PROVISIONED is only worth it if you know your steady-state RCU/WCU."
  type        = string
  default     = "PAY_PER_REQUEST"
}

variable "state_table_point_in_time_recovery" {
  description = "Enable PITR on the state table. Recommended for production — restoring DynamoDB without it requires backups you've remembered to take."
  type        = bool
  default     = true
}

# S3 ---------------------------------------------------------------------

variable "summary_bucket_name" {
  description = "S3 bucket for end-of-run summary artifacts (CSV+JSON). Must be globally unique. Leave empty to skip bucket creation entirely (the operator runs without S3 upload)."
  type        = string
  default     = ""
}

variable "summary_bucket_force_destroy" {
  description = "Allow Terraform to delete the bucket even when it contains objects. Convenient for dev; dangerous for production."
  type        = bool
  default     = false
}

variable "summary_bucket_lifecycle_expiration_days" {
  description = "Days after which summary objects expire. 0 disables the lifecycle rule."
  type        = number
  default     = 365
}

# IAM --------------------------------------------------------------------

variable "operator_role_name" {
  description = "Name of the IAM role the operator pod assumes (via Pod Identity or IRSA). Match this to the EKS Pod Identity association you create out-of-band."
  type        = string
  default     = "image-mover-operator"
}

variable "destination_account_ids" {
  description = "AWS account IDs where the operator will assume the per-account ECR role. The operator's role will be granted sts:AssumeRole on arn:aws:iam::<account>:role/<destination_role_name> for each entry."
  type        = list(string)
  default     = []

  validation {
    condition     = alltrue([for a in var.destination_account_ids : can(regex("^[0-9]{12}$", a))])
    error_message = "Each destination_account_ids entry must be a 12-digit AWS account ID."
  }
}

variable "destination_role_name" {
  description = "Name of the per-account image-mover role in every destination account. The operator AssumeRoles into this name in each account."
  type        = string
  default     = "image-mover"
}

# Pod Identity association -------------------------------------------------

variable "pod_identity" {
  description = <<-EOT
    EKS Pod Identity association. When non-null, Terraform creates an
    aws_eks_pod_identity_association so the operator pod's ServiceAccount
    automatically receives this module's IAM role at runtime.

    Set to null to skip and create the association manually (or use IRSA via
    the chart's serviceAccount.annotations).
  EOT
  type = object({
    cluster_name         = string
    namespace            = string
    service_account_name = string
  })
  default = null
}
