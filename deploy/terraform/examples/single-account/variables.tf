variable "region" {
  description = "AWS region. The DDB table and S3 bucket land here; ECR is regional too."
  type        = string
  default     = "us-west-2"
}

variable "summary_bucket_name" {
  description = "S3 bucket for end-of-run summaries. Must be globally unique."
  type        = string
}

variable "summary_bucket_force_destroy" {
  description = "Allow Terraform to destroy a non-empty bucket. Convenient for the smoke-test cycle; never set true in production."
  type        = bool
  default     = true
}

variable "operator_role_name" {
  description = "Name of the operator IAM role."
  type        = string
  default     = "image-mover-operator"
}

variable "destination_role_name" {
  description = "Name of the per-account ECR role the operator AssumeRoles into."
  type        = string
  default     = "image-mover"
}

variable "state_table_name" {
  description = "DynamoDB engine state table name."
  type        = string
  default     = "image-mover-state"
}

variable "ecr_repository_name_prefixes" {
  description = "ECR repo prefixes the destination role may push to. Default ['*'] is the broadest grant — tighten in production."
  type        = list(string)
  default     = ["*"]
}

variable "ecr_repository_creation_template_enabled" {
  description = "Provision an ECR repository creation template so the first push to a new repo triggers ECR to create it with our preferred encryption + lifecycle settings. Required for the operator's create-on-push pattern to work — without a template, ECR returns NAME_UNKNOWN."
  type        = bool
  default     = true
}

variable "ecr_repository_creation_template_prefix" {
  description = "Prefix the creation template applies to. 'ROOT' matches every repository name; tighten in production (e.g. 'platform/*')."
  type        = string
  default     = "ROOT"
}

variable "ecr_repository_creation_template_lifecycle_policy" {
  description = "Lifecycle policy JSON applied to repos auto-created by the template. Default purges untagged images after 14 days; empty disables."
  type        = string
  default     = <<-EOT
    {
      "rules": [
        {
          "rulePriority": 1,
          "description": "Purge untagged images after 14 days",
          "selection": {
            "tagStatus": "untagged",
            "countType": "sinceImagePushed",
            "countUnit": "days",
            "countNumber": 14
          },
          "action": { "type": "expire" }
        }
      ]
    }
  EOT
}

variable "pod_identity" {
  description = <<-EOT
    Optional EKS Pod Identity association. When set, the operator role is
    automatically attached to the operator's ServiceAccount in the cluster.
    Set to null to skip and use IRSA (the helm chart's serviceAccount.annotations).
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
