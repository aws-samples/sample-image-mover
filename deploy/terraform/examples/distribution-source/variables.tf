variable "region" {
  description = "AWS region the bucket and IAM resources land in."
  type        = string
  default     = "us-east-2"
}

variable "bucket_name" {
  description = "S3 bucket where the Distribution registry stores its blobs and manifests. Must be globally unique."
  type        = string
}

variable "bucket_force_destroy" {
  description = "Allow Terraform to destroy a non-empty bucket. Convenient for the smoke-test cycle; never set true in production."
  type        = bool
  default     = true
}

variable "role_name" {
  description = "Name of the IAM role the Distribution pod assumes (via Pod Identity or IRSA)."
  type        = string
  default     = "distribution-registry"
}

variable "pod_identity" {
  description = <<-EOT
    Optional EKS Pod Identity association. When set, the Distribution role
    is automatically attached to the chart's ServiceAccount. Set to null to
    skip and use IRSA (the chart's serviceAccount.annotations).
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
  default = {
    Project = "image-mover"
  }
}
