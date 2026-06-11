terraform {
  required_version = ">= 1.5.0"

  required_providers {
    aws = {
      source  = "hashicorp/aws"
      version = ">= 5.50.0"
    }
  }
}

# Note: cross-account callers should pass an explicit `providers = { aws =
# aws.dest_<n> }` block when invoking this module so each instance lands in
# its own destination account. The single-account example omits it because
# the operator and destination share the default provider.
