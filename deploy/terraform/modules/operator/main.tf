data "aws_partition" "current" {}
data "aws_region" "current" {}
data "aws_caller_identity" "current" {}

locals {
  partition = data.aws_partition.current.partition
  region    = data.aws_region.current.id
  account   = data.aws_caller_identity.current.account_id

  destination_role_arns = [
    for acct in var.destination_account_ids :
    "arn:${local.partition}:iam::${acct}:role/${var.destination_role_name}"
  ]
}

# DynamoDB state table -----------------------------------------------------

resource "aws_dynamodb_table" "state" {
  name         = var.state_table_name
  billing_mode = var.state_table_billing_mode
  hash_key     = "id"

  attribute {
    name = "id"
    type = "S"
  }

  point_in_time_recovery {
    enabled = var.state_table_point_in_time_recovery
  }

  server_side_encryption {
    enabled = true
  }

  tags = merge(var.tags, { Name = var.state_table_name })
}

# S3 summary bucket --------------------------------------------------------

resource "aws_s3_bucket" "summary" {
  count = var.summary_bucket_name == "" ? 0 : 1

  bucket        = var.summary_bucket_name
  force_destroy = var.summary_bucket_force_destroy

  tags = merge(var.tags, { Name = var.summary_bucket_name })
}

resource "aws_s3_bucket_public_access_block" "summary" {
  count = length(aws_s3_bucket.summary)

  bucket                  = aws_s3_bucket.summary[0].id
  block_public_acls       = true
  block_public_policy     = true
  ignore_public_acls      = true
  restrict_public_buckets = true
}

resource "aws_s3_bucket_server_side_encryption_configuration" "summary" {
  count = length(aws_s3_bucket.summary)

  bucket = aws_s3_bucket.summary[0].id

  rule {
    apply_server_side_encryption_by_default {
      sse_algorithm = "AES256"
    }
  }
}

resource "aws_s3_bucket_versioning" "summary" {
  count = length(aws_s3_bucket.summary)

  bucket = aws_s3_bucket.summary[0].id
  versioning_configuration {
    status = "Enabled"
  }
}

resource "aws_s3_bucket_lifecycle_configuration" "summary" {
  count = length(aws_s3_bucket.summary) > 0 && var.summary_bucket_lifecycle_expiration_days > 0 ? 1 : 0

  bucket = aws_s3_bucket.summary[0].id

  rule {
    id     = "expire-old-summaries"
    status = "Enabled"

    filter {
      prefix = "image-mover/"
    }

    expiration {
      days = var.summary_bucket_lifecycle_expiration_days
    }

    noncurrent_version_expiration {
      noncurrent_days = 30
    }
  }
}

# Operator IAM role --------------------------------------------------------
#
# The trust policy depends on whether you wire Pod Identity (default) or
# fall back to IRSA. We allow EKS Pod Identity's pods.eks.amazonaws.com
# unconditionally; IRSA users override the trust policy out-of-band by
# replacing this role's trust relationship.

data "aws_iam_policy_document" "operator_trust" {
  statement {
    effect  = "Allow"
    actions = ["sts:AssumeRole", "sts:TagSession"]

    principals {
      type        = "Service"
      identifiers = ["pods.eks.amazonaws.com"]
    }
  }
}

resource "aws_iam_role" "operator" {
  name               = var.operator_role_name
  assume_role_policy = data.aws_iam_policy_document.operator_trust.json
  description        = "image-mover operator pod identity. Has DDB+S3 access in this account, and AssumeRole into per-destination-account image-mover roles."

  tags = var.tags
}

# Inline policy: DDB state table + S3 summary bucket + cross-account AssumeRole.

data "aws_iam_policy_document" "operator_inline" {
  statement {
    sid    = "StateTable"
    effect = "Allow"
    actions = [
      "dynamodb:GetItem",
      "dynamodb:BatchGetItem",
      "dynamodb:PutItem",
      "dynamodb:UpdateItem",
      "dynamodb:Scan",
      "dynamodb:DescribeTable",
    ]
    resources = [aws_dynamodb_table.state.arn]
  }

  dynamic "statement" {
    for_each = length(aws_s3_bucket.summary) > 0 ? [1] : []
    content {
      sid    = "SummaryBucketObjects"
      effect = "Allow"
      actions = [
        "s3:PutObject",
        "s3:GetObject",
        "s3:AbortMultipartUpload",
      ]
      resources = ["${aws_s3_bucket.summary[0].arn}/image-mover/*"]
    }
  }

  dynamic "statement" {
    for_each = length(aws_s3_bucket.summary) > 0 ? [1] : []
    content {
      sid       = "SummaryBucketList"
      effect    = "Allow"
      actions   = ["s3:ListBucket"]
      resources = [aws_s3_bucket.summary[0].arn]
      condition {
        test     = "StringLike"
        variable = "s3:prefix"
        values   = ["image-mover/*"]
      }
    }
  }

  dynamic "statement" {
    for_each = length(local.destination_role_arns) > 0 ? [1] : []
    content {
      sid    = "AssumeIntoDestinationAccounts"
      effect = "Allow"
      # sts:TagSession lets the operator role pass session tags through to
      # the destination role. EKS Pod Identity injects tags on the source
      # session; without this action, role chaining fails.
      actions   = ["sts:AssumeRole", "sts:TagSession"]
      resources = local.destination_role_arns
    }
  }
}

resource "aws_iam_role_policy" "operator_inline" {
  name   = "${var.operator_role_name}-inline"
  role   = aws_iam_role.operator.id
  policy = data.aws_iam_policy_document.operator_inline.json
}

# Optional: EKS Pod Identity association.

resource "aws_eks_pod_identity_association" "operator" {
  count = var.pod_identity == null ? 0 : 1

  cluster_name    = var.pod_identity.cluster_name
  namespace       = var.pod_identity.namespace
  service_account = var.pod_identity.service_account_name
  role_arn        = aws_iam_role.operator.arn

  tags = var.tags
}
