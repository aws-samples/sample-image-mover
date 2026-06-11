data "aws_partition" "current" {}
data "aws_region" "current" {}
data "aws_caller_identity" "current" {}

# S3 bucket for Distribution blobs/manifests ------------------------------

resource "aws_s3_bucket" "registry" {
  bucket        = var.bucket_name
  force_destroy = var.bucket_force_destroy

  tags = merge(var.tags, { Name = var.bucket_name })
}

resource "aws_s3_bucket_public_access_block" "registry" {
  bucket                  = aws_s3_bucket.registry.id
  block_public_acls       = true
  block_public_policy     = true
  ignore_public_acls      = true
  restrict_public_buckets = true
}

resource "aws_s3_bucket_server_side_encryption_configuration" "registry" {
  bucket = aws_s3_bucket.registry.id

  rule {
    apply_server_side_encryption_by_default {
      sse_algorithm = "AES256"
    }
  }
}

# Versioning isn't enabled by default: Distribution treats the bucket as the
# source of truth and frequently rewrites manifest tags. Versioning would
# accumulate object versions for every retag with no operational benefit.
# Operators who need point-in-time recovery should enable it explicitly via
# `terraform import` + a manual versioning block — it's cheap to add later.

resource "aws_s3_bucket_lifecycle_configuration" "registry" {
  count  = var.bucket_lifecycle_abort_incomplete_uploads_days > 0 ? 1 : 0
  bucket = aws_s3_bucket.registry.id

  rule {
    id     = "abort-incomplete-multipart"
    status = "Enabled"

    # Empty filter => apply to all objects.
    filter {}

    abort_incomplete_multipart_upload {
      days_after_initiation = var.bucket_lifecycle_abort_incomplete_uploads_days
    }
  }
}

# IAM role for the Distribution pod ---------------------------------------

data "aws_iam_policy_document" "trust" {
  statement {
    effect  = "Allow"
    actions = ["sts:AssumeRole", "sts:TagSession"]

    principals {
      type        = "Service"
      identifiers = ["pods.eks.amazonaws.com"]
    }
  }
}

resource "aws_iam_role" "registry" {
  name               = var.role_name
  assume_role_policy = data.aws_iam_policy_document.trust.json
  description        = "Distribution registry pod identity. Reads/writes the registry's S3 backing bucket."
  tags               = var.tags
}

# Permissions match the Distribution S3 driver's documented requirements.
data "aws_iam_policy_document" "s3" {
  statement {
    sid    = "BucketLevel"
    effect = "Allow"
    actions = [
      "s3:ListBucket",
      "s3:GetBucketLocation",
      "s3:ListBucketMultipartUploads",
    ]
    resources = [aws_s3_bucket.registry.arn]
  }

  statement {
    sid    = "ObjectLevel"
    effect = "Allow"
    actions = [
      "s3:PutObject",
      "s3:GetObject",
      "s3:DeleteObject",
      "s3:ListMultipartUploadParts",
      "s3:AbortMultipartUpload",
    ]
    resources = ["${aws_s3_bucket.registry.arn}/*"]
  }
}

resource "aws_iam_role_policy" "s3" {
  name   = "${var.role_name}-s3"
  role   = aws_iam_role.registry.id
  policy = data.aws_iam_policy_document.s3.json
}

# Optional: EKS Pod Identity association ---------------------------------

resource "aws_eks_pod_identity_association" "registry" {
  count = var.pod_identity == null ? 0 : 1

  cluster_name    = var.pod_identity.cluster_name
  namespace       = var.pod_identity.namespace
  service_account = var.pod_identity.service_account_name
  role_arn        = aws_iam_role.registry.arn

  tags = var.tags
}
