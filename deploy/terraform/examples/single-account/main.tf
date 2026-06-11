provider "aws" {
  region = var.region
}

data "aws_caller_identity" "current" {}

# Operator-account resources: DDB, S3, IAM role with AssumeRole grants
# pre-wired for THIS account's destination role.

module "operator" {
  source = "../../modules/operator"

  state_table_name             = var.state_table_name
  summary_bucket_name          = var.summary_bucket_name
  summary_bucket_force_destroy = var.summary_bucket_force_destroy
  operator_role_name           = var.operator_role_name
  destination_role_name        = var.destination_role_name

  # Single-account smoke: this account is also the destination.
  destination_account_ids = [data.aws_caller_identity.current.account_id]

  pod_identity = var.pod_identity

  tags = var.tags
}

# Destination-account role. In the single-account smoke layout the operator
# role and this role coexist; the operator AssumeRoles into this role even
# though it could (in principle) talk to ECR directly. We keep the AssumeRole
# hop so the same code path covers production multi-account deployments.

module "destination" {
  source = "../../modules/destination"

  operator_role_arn            = module.operator.operator_role_arn
  role_name                    = var.destination_role_name
  ecr_repository_name_prefixes = var.ecr_repository_name_prefixes

  ecr_repository_creation_template_enabled          = var.ecr_repository_creation_template_enabled
  ecr_repository_creation_template_prefix           = var.ecr_repository_creation_template_prefix
  ecr_repository_creation_template_lifecycle_policy = var.ecr_repository_creation_template_lifecycle_policy

  tags = var.tags
}
