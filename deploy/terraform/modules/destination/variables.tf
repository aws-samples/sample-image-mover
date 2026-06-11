variable "operator_role_arn" {
  description = "ARN of the operator role allowed to AssumeRole into this destination role. Output from the operator module."
  type        = string

  validation {
    condition     = can(regex("^arn:aws[a-z-]*:iam::[0-9]{12}:role/", var.operator_role_arn))
    error_message = "operator_role_arn must be an IAM role ARN."
  }
}

variable "expected_external_id" {
  description = <<-EOT
    Optional sts:ExternalId condition added to this role's trust policy.
    EKS Pod Identity auto-injects an externalId of the form
    "<region>/<operator-account>/<cluster-name>/<namespace>/<service-account>"
    when chaining; pinning it here blocks confused-deputy attacks where
    other principals in the operator account try to abuse the trust.

    Leave empty (the default) only for single-account smoke layouts where
    the operator and destination live in the same account and there are no
    other principals worth defending against. For real multi-account
    deployments, populate this variable with the cluster's expected value.
  EOT
  type        = string
  default     = ""
}

variable "role_name" {
  description = "Name of the per-account image-mover role created here. Must match the operator's --ecr-role-name flag."
  type        = string
  default     = "image-mover"
}

variable "tags" {
  description = "Tags applied to every resource."
  type        = map(string)
  default     = {}
}

variable "ecr_repository_name_prefixes" {
  description = "Repository name prefixes (without the registry host) the operator is allowed to push/pull. Default ['*'] is the broadest grant; tighten in production to e.g. ['platform/*', 'team-payments/*']."
  type        = list(string)
  default     = ["*"]

  validation {
    condition     = length(var.ecr_repository_name_prefixes) > 0
    error_message = "ecr_repository_name_prefixes must not be empty; use ['*'] if you intend an unrestricted grant."
  }
}

variable "ecr_repository_creation_template_enabled" {
  description = "Provision an ECR repository creation template so create-on-push picks up encryption + lifecycle settings the engine relies on."
  type        = bool
  default     = false
}

variable "ecr_repository_creation_template_prefix" {
  description = "Prefix used by the repository creation template. Only used when ecr_repository_creation_template_enabled = true."
  type        = string
  default     = "ROOT"
}

variable "ecr_repository_creation_template_lifecycle_policy" {
  description = "Lifecycle policy JSON applied to repos created via the template. Empty disables."
  type        = string
  default     = ""
}
