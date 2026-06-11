# image-mover — Product Overview

## Problem
We need to move container images from a self-hosted [Distribution](https://github.com/distribution/distribution) registry to **Amazon ECR private registries** spread across **multiple AWS accounts** (per team / environment). The source registry is large: **>1000 repositories and >10 TB**.

Two distinct workflows must be supported:

1. **Bulk cutover** — a one-time migration sweep run by the platform team, with rich filtering, parallelism, resumability, and observability.
2. **Ongoing self-service** — a long-lived capability that lets developers move stragglers and newly created repos themselves, without filing a ticket.

The two workflows share enough internals that we'll build them on a **common Go engine** but ship them as two products with separate PRDs:

| Component | PRD | Audience | How it copies |
| --- | --- | --- | --- |
| **`image-mover-operator`** (Kubebuilder controller + `MigrationRun` CRD) | covered in bulk PRD | — | Reconciles `MigrationRun` CRs using the operator's own AWS identity. **Bulk only.** |
| **`image-mover-bulk`** (CLI) | [`01-prd-bulk-migration.md`](01-prd-bulk-migration.md) | Platform / SRE operators | Emits `MigrationRun` CRs; the operator does the work. |
| **`image-mover-self-service`** (web/API service) | [`02-prd-self-service.md`](02-prd-self-service.md) | Application developers | Runs the shared engine **in-process** using AWS credentials derived from the user's OIDC token (`AssumeRoleWithWebIdentity`). Does not use the operator. |

The shared engine **library** is used by both paths. The invocation differs because end-to-end registry-enforced authz requires the user's credentials to reach ECR for self-service migrations.

A third document, [`03-shared-engine.md`](03-shared-engine.md), describes the shared Go library both products depend on so we don't repeat ourselves across PRDs.

## Non-negotiable design choices (set up-front by the user)

These are decided already and are not open questions in the PRDs:

- **Language:** Go.
- **Image copy mechanism:** [`crane`](https://github.com/google/go-containerregistry/tree/main/cmd/crane) — invoked as a library (`github.com/google/go-containerregistry/pkg/crane` and the lower-level `pkg/v1/remote`), not shelled out. This gives us streaming layer copy without re-pulling/pushing through local disk.
- **Associated artifacts are migrated with the image:** for every image we copy, we also copy any **cosign signatures, SBOMs, in-toto attestations, and other OCI 1.1 referrers** that point at that image's manifest digest. Discovery uses the OCI **Referrers API** (`/v2/<repo>/referrers/<digest>`) where both registries support it, falling back to the cosign **tag scheme** (`sha256-<hex>.sig`, `.sbom`, `.att`) when they don't. Details are in [`03-shared-engine.md`](03-shared-engine.md). This means signatures and SBOMs survive the migration — we're not re-signing or re-generating them, just copying the bytes.
- **ECR authentication:** **EKS Pod Identity** (preferred) or IRSA, plus the AWS SDK for Go. Each pod assumes an AWS role through Pod Identity; the engine then calls `ecr:GetAuthorizationToken` via the SDK and wraps the result in a `go-containerregistry` `authn.Keychain`. The [amazon-ecr-credential-helper](https://github.com/awslabs/amazon-ecr-credential-helper) is **not** a dependency — it exists to bridge Docker config to AWS creds, which is unnecessary when we already have AWS creds in-process. No long-lived registry passwords.
- **Repository creation:** ECR **create-on-push** with **repository creation templates** — the destination repo, encryption settings, scan-on-push, lifecycle policy, and tags are all materialized by ECR itself the first time we push. The migrator never calls `CreateRepository` directly.
- **Runtime:** Amazon EKS. The operator and self-service service run in the same cluster; the bulk CLI runs anywhere with `kubectl` access.
- **Operator framework (bulk only):** [Kubebuilder](https://book.kubebuilder.io/) with `controller-runtime`. The operator owns a `MigrationRun` CRD that the bulk CLI submits to. Self-service does **not** use the operator; see "Architectural consequence" below.
- **ECR account topology:** multiple AWS accounts; routing from a source repo path to a destination account is policy-driven (see shared engine doc).
- **Self-service authentication:** OIDC against the corporate IdP. Every authenticated user has an identity (`sub`, `email`, claims).
- **Self-service authorization (registry-enforced, not app-enforced):** the self-service product evaluates **no authz policy of its own**. The source and destination registries are the gate.
  - **Source (Distribution):** uses OAuth/OIDC bearer tokens via Distribution's [token auth spec](https://distribution.github.io/distribution/spec/auth/token/). The user's corporate OIDC token is exchanged for a short-lived registry token at a token service; the registry filters catalog/tag/pull responses by what that token authorizes. Concrete deployment details (token service URL, claim mapping) are TBD with the registry owner.
  - **Destination (ECR):** uses AWS IAM. The self-service service calls **`sts:AssumeRoleWithWebIdentity`** with the user's OIDC token to obtain short-lived AWS credentials *for the user*, then calls `ecr:GetAuthorizationToken` with those credentials. ECR enforces IAM permissions against the user's identity, not the service's. This requires the corporate IdP to be registered as an OIDC provider in each destination AWS account and a per-user-identifiable IAM role (or trust policy) in place.
- **Architectural consequence — copy paths diverge:** because the user's short-lived credentials must perform the push for ECR to enforce against the user's IAM identity, **self-service runs the engine library in-process** (not through the operator). The operator + `MigrationRun` CRD path is **bulk-only**. The shared engine *library* is still shared; the invocation differs.

## What's intentionally out of scope (for now)

- Migrating from registries other than Distribution (Harbor, GHCR, GCR, …).
- Two-way sync or keeping source and destination in lockstep after cutover.
- Mutating images (re-signing, re-labeling, vulnerability re-scanning).
- Migrating **standalone** OCI artifacts that aren't container images and aren't referrers of images — Helm charts, ML model artifacts, generic OCI blobs that live on their own tags. (Crane can copy them, but ECR compatibility per artifact type needs per-type validation that's out of scope for v1.) Note: this exclusion does **not** apply to signatures, SBOMs, and attestations that *reference* a migrated image — those come along with the image, see above.

## Reading order

1. This overview.
2. `03-shared-engine.md` — understand the building blocks first.
3. `01-prd-bulk-migration.md` — the bigger of the two products; gets us off the source registry.
4. `02-prd-self-service.md` — the long-tail product.
