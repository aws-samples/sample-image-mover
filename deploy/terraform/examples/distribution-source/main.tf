provider "aws" {
  region = var.region
}

module "distribution_source" {
  source = "../../modules/distribution-source"

  bucket_name          = var.bucket_name
  bucket_force_destroy = var.bucket_force_destroy
  role_name            = var.role_name
  pod_identity         = var.pod_identity
  tags                 = var.tags
}
