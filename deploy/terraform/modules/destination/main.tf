data "aws_partition" "current" {}
data "aws_region" "current" {}
data "aws_caller_identity" "current" {}

locals {
  partition = data.aws_partition.current.partition
  region    = data.aws_region.current.id
  account   = data.aws_caller_identity.current.account_id

  ecr_repo_arns = [
    for prefix in var.ecr_repository_name_prefixes :
    "arn:${local.partition}:ecr:${local.region}:${local.account}:repository/${prefix}"
  ]
}

# Trust policy: only the operator role in the operator account may assume this.

data "aws_iam_policy_document" "trust" {
  statement {
    effect = "Allow"

    # sts:TagSession is required because EKS Pod Identity always tags the
    # session it creates for the operator role; those tags propagate through
    # role chaining, and the destination role must explicitly permit
    # TagSession or AssumeRole here will return AccessDenied.
    actions = ["sts:AssumeRole", "sts:TagSession"]

    principals {
      type        = "AWS"
      identifiers = [var.operator_role_arn]
    }

    # Optional externalId condition. When set, only sessions whose
    # sts:ExternalId matches the configured value can assume this role —
    # blocking confused-deputy attacks where another principal in the
    # operator account tries to abuse the trust. Pod Identity auto-injects
    # the externalId in the form
    # "<region>/<operator-account>/<cluster-name>/<namespace>/<service-account>".
    dynamic "condition" {
      for_each = var.expected_external_id == "" ? [] : [1]
      content {
        test     = "StringEquals"
        variable = "sts:ExternalId"
        values   = [var.expected_external_id]
      }
    }
  }
}

resource "aws_iam_role" "this" {
  name               = var.role_name
  assume_role_policy = data.aws_iam_policy_document.trust.json
  description        = "image-mover destination-account role. Trusted only by the operator role; grants ECR push/pull within configured prefixes."
  tags               = var.tags
}

# ECR push/pull permissions, scoped to the configured repository prefixes.

data "aws_iam_policy_document" "ecr" {
  # ecr:GetAuthorizationToken cannot be scoped to a resource — the token is
  # account-level. This is the only "*" resource line we tolerate.
  statement {
    sid       = "GetAuthorizationToken"
    effect    = "Allow"
    actions   = ["ecr:GetAuthorizationToken"]
    resources = ["*"]
  }

  statement {
    sid    = "PushPull"
    effect = "Allow"
    actions = [
      # read
      "ecr:BatchCheckLayerAvailability",
      "ecr:BatchGetImage",
      "ecr:DescribeImages",
      "ecr:DescribeRepositories",
      "ecr:GetDownloadUrlForLayer",
      "ecr:ListImages",
      # write (create-on-push uses BatchCheckLayerAvailability + InitiateLayerUpload)
      "ecr:CreateRepository",
      "ecr:InitiateLayerUpload",
      "ecr:UploadLayerPart",
      "ecr:CompleteLayerUpload",
      "ecr:PutImage",
    ]
    resources = local.ecr_repo_arns
  }
}

resource "aws_iam_role_policy" "ecr" {
  name   = "${var.role_name}-ecr"
  role   = aws_iam_role.this.id
  policy = data.aws_iam_policy_document.ecr.json
}

# Optional: ECR repository creation template. The PRD relies on create-on-push
# picking up encryption + lifecycle from a pre-configured template (see
# docs/03-shared-engine.md §"ECR create-on-push + repo templates").

resource "aws_ecr_repository_creation_template" "this" {
  count = var.ecr_repository_creation_template_enabled ? 1 : 0

  prefix      = var.ecr_repository_creation_template_prefix
  description = "Template for image-mover-created repos in this account."
  # CREATE_ON_PUSH is the trigger we need: when a `docker push` / crane push
  # targets a repo that doesn't exist, ECR creates it on the fly using this
  # template's settings (otherwise the push fails with NAME_UNKNOWN).
  # REPLICATION and PULL_THROUGH_CACHE are kept so the template also covers
  # those flows, but the operator's hot path is CREATE_ON_PUSH.
  applied_for          = ["CREATE_ON_PUSH", "REPLICATION", "PULL_THROUGH_CACHE"]
  image_tag_mutability = "MUTABLE"

  encryption_configuration {
    encryption_type = "AES256"
  }

  lifecycle_policy = var.ecr_repository_creation_template_lifecycle_policy
}
