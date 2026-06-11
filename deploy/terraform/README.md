# Terraform blueprints for image-mover

Provisions the AWS resources the operator and the source registry need:

- **Operator account:** DynamoDB state table, S3 summary bucket, IAM role
  trusted by EKS Pod Identity (or annotated for IRSA), with permissions to
  read/write the state table, write summary objects under the `image-mover/`
  prefix, and `sts:AssumeRole` into a list of destination accounts.
  Optionally, an `aws_eks_pod_identity_association` so the operator's
  ServiceAccount picks up the role automatically.
- **Destination account(s):** Per-account `image-mover` IAM role, trusted by
  the operator role, with ECR push/pull permissions scoped to a list of repo
  prefixes. Optionally, an ECR repository creation template for create-on-push.
- **Source registry (Distribution):** S3 bucket for blob/manifest storage and
  IAM role with the exact S3 driver permission set, paired with the
  [distribution Helm chart](../helm/distribution/).

## Layout

```
deploy/terraform/
  modules/
    operator/             # operator-account resources
    destination/          # per-destination-account resources
    distribution-source/  # source-side S3 bucket + IAM role for Distribution
  examples/
    single-account/        # operator + destination, smallest smoke layout
    distribution-source/   # region-aware wrapper around modules/distribution-source
```

## Modules vs examples

Modules don't pin a region — that's the caller's decision (Terraform best
practice). They expose `data "aws_region" "current"` which reads from
whatever `provider "aws"` block the caller defined. If you `terraform apply`
inside `modules/distribution-source` directly, there's no provider block and
no region — set `AWS_REGION` in the env, or use the `examples/distribution-source`
wrapper which exposes `region` as a variable.

The `examples/` directories are intentionally thin: they hold one
`provider "aws"` block + one or more `module` calls + outputs. They exist so
each runnable layout has its own `terraform.tfvars`.

## Format and validate

From the repo root:

```sh
make tf-fmt          # format every Terraform file
make tf-fmt-check    # CI-friendly: fail on unformatted files, don't modify
make tf-validate     # init + validate every module + every example
```

These wrap `terraform fmt` and `terraform validate`; you can call them
directly from each module directory if you prefer.

## Quick start (single account)

```sh
cd deploy/terraform/examples/single-account
cp terraform.tfvars.example terraform.tfvars
# edit terraform.tfvars — at minimum set summary_bucket_name to a globally-unique name
terraform init
terraform apply
```

After apply:

```sh
terraform output -raw helm_values > /tmp/values.yaml
helm install image-mover-operator ../../../helm/image-mover-operator \
  -n image-mover --create-namespace \
  -f /tmp/values.yaml \
  --set image.tag=v0.3.0
```

`terraform output helm_install_hint` prints a self-contained `helm install`
command pre-filled with this stack's outputs.

## Multi-account layout

Real production wiring uses one **operator** module instance in the operator
account and one **destination** module instance per destination account. The
modules are wired together by passing `operator_role_arn` from the operator
output into each destination, and the list of destination account IDs into
the operator's `destination_account_ids`.

```hcl
provider "aws" {
  alias  = "operator"
  region = "us-west-2"
}

provider "aws" {
  alias  = "dest_a"
  region = "us-west-2"
  assume_role { role_arn = "arn:aws:iam::222222222222:role/terraform" }
}

provider "aws" {
  alias  = "dest_b"
  region = "us-east-1"
  assume_role { role_arn = "arn:aws:iam::333333333333:role/terraform" }
}

module "operator" {
  source    = "../../modules/operator"
  providers = { aws = aws.operator }

  destination_account_ids = ["222222222222", "333333333333"]
  destination_role_name   = "image-mover"
  summary_bucket_name     = "platform-image-mover-summaries"
}

module "dest_a" {
  source    = "../../modules/destination"
  providers = { aws = aws.dest_a }

  operator_role_arn            = module.operator.operator_role_arn
  ecr_repository_name_prefixes = ["team-payments/*"]
  expected_external_id         = local.expected_external_id
}

module "dest_b" {
  source    = "../../modules/destination"
  providers = { aws = aws.dest_b }

  operator_role_arn            = module.operator.operator_role_arn
  ecr_repository_name_prefixes = ["infra/*"]
  expected_external_id         = local.expected_external_id
}

locals {
  # EKS Pod Identity injects this externalId on every chained AssumeRole.
  # Pinning the destination trust policies to the same string blocks any
  # other principal in the operator account from abusing the trust.
  expected_external_id = "us-west-2/111111111111/platform-prod/image-mover/image-mover-operator"
}
```

## Cross-account trust

Pod Identity → cross-account AssumeRole has two requirements the modules
already encode, plus one optional safeguard you should turn on for
multi-account deployments:

1. **`sts:TagSession` on both ends.** Pod Identity tags every session it
   creates for the operator role. Those tags propagate through role
   chaining, and the destination role must explicitly allow `sts:TagSession`
   in its trust policy or `AssumeRole` will return AccessDenied. Both modules
   already include `sts:TagSession` in the relevant statements; nothing for
   you to do.

2. **Destination trust principal pinned to the operator role ARN.** That's
   `var.operator_role_arn`. The destination role only ever trusts that one
   principal — not the whole operator account — so adding new IAM users or
   roles in the operator account doesn't accidentally grant them ECR push
   rights.

3. **`sts:ExternalId` condition (recommended for multi-account).** Pod
   Identity auto-injects an externalId of the form
   `<region>/<source-account>/<cluster-name>/<namespace>/<service-account>`.
   Without an `sts:ExternalId` condition on the destination trust policy,
   any principal in the operator account that *somehow* gains AssumeRole
   on the destination ARN can use it. With the condition, only the
   specific Pod Identity association can. Pass `expected_external_id` to
   each destination module to enable.

The format is fixed by AWS Pod Identity. Compute the value from your
cluster's identifiers — for the example above:

  `us-west-2/111111111111/platform-prod/image-mover/image-mover-operator`

= `<region>/<operator-account-id>/<cluster-name>/<chart-namespace>/<chart-serviceAccount-name>`.
Where the chart's defaults give `image-mover` for both the namespace and the
ServiceAccount name.

## Outputs you'll wire to Helm

### `operator` module → `image-mover-operator` chart

| Terraform output | Helm value | Notes |
| --- | --- | --- |
| `operator_role_arn` | `serviceAccount.annotations.eks\.amazonaws\.com/role-arn` | IRSA fallback. Skip if Pod Identity is set up. |
| `state_table_name` | `controller.stateTable` | DynamoDB table name. |
| `summary_bucket_name` | `controller.summaryBucket` | S3 bucket; empty disables artifact upload. |
| `destination_role_name` | `controller.ecrRoleName` | Same role name in every destination account by design. |

### `distribution-source` module → `distribution` chart

| Terraform output | Helm value | Notes |
| --- | --- | --- |
| `bucket_name` | `storage.s3.bucket` | |
| `bucket_region` | `storage.s3.region` | |
| `role_arn` | `serviceAccount.annotations.eks\.amazonaws\.com/role-arn` | IRSA fallback. Skip if `pod_identity` is set on the module. |

Each module's `helm_values` output renders the relevant subset into a
ready-to-feed YAML block.
