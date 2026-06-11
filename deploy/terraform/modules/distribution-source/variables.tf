variable "bucket_name" {
  description = "S3 bucket where the Distribution registry stores its blobs and manifests. Must be globally unique."
  type        = string
}

variable "bucket_force_destroy" {
  description = "Allow Terraform to destroy a non-empty bucket. Convenient for the smoke-test cycle; never set true in production."
  type        = bool
  default     = false
}

variable "bucket_lifecycle_abort_incomplete_uploads_days" {
  description = "Days after which incomplete multipart uploads are aborted. Distribution uses multipart for large layers; failed pushes leave fragments behind that cost money. 7 days is a sensible default."
  type        = number
  default     = 7
}

variable "role_name" {
  description = "Name of the IAM role the Distribution pod assumes (via Pod Identity or IRSA)."
  type        = string
  default     = "distribution-registry"
}

variable "pod_identity" {
  description = <<-EOT
    EKS Pod Identity association. When non-null, Terraform creates an
    aws_eks_pod_identity_association so the Distribution pod's ServiceAccount
    automatically receives the IAM role at runtime.

    Set to null to skip and use IRSA (annotate the chart's ServiceAccount with
    eks.amazonaws.com/role-arn instead).
  EOT
  type = object({
    cluster_name         = string
    namespace            = string
    service_account_name = string
  })
  default = null
}

variable "tags" {
  description = "Tags applied to every resource."
  type        = map(string)
  default     = {}
}
