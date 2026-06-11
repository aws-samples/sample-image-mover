# Shared Engine — `pkg/mover`

This document is **not a PRD**. It describes the internal Go library that both `image-mover-bulk` and `image-mover-self-service` depend on. Both PRDs reference it so they don't have to redefine the same primitives.

## Responsibilities

The shared engine handles everything that is the same between bulk and self-service:

1. Talking to the **source** Distribution registry (catalog, list-tags, manifest fetch, auth).
2. Talking to **destination** ECR registries across multiple AWS accounts. The engine takes its ECR keychain as an input from the caller — the operator builds it from EKS Pod Identity + `sts:AssumeRole`, while self-service builds it per-request from `sts:AssumeRoleWithWebIdentity` against the user's OIDC token. In both cases the keychain wraps `ecr:GetAuthorizationToken`; the [amazon-ecr-credential-helper](https://github.com/awslabs/amazon-ecr-credential-helper) is not used.
3. Copying an image (manifest + all referenced layers + config) using **crane as a library**.
4. Routing a source repo path to a destination ECR registry (account + region).
5. Filtering candidate images.
6. Recording per-image migration state so retries are idempotent and resumable.

The engine exposes a small Go API; both products are thin shells around it.

## Package layout (proposed)

```
pkg/
  mover/
    source/      # Distribution registry client (catalog, list-tags, manifest HEAD)
    dest/        # ECR registry client + Pod-Identity-backed AWS keychain wrapper
    copy/        # crane-based image copier; idempotency check via manifest digest HEAD
    referrers/   # discovers signatures/SBOMs/attestations associated with an image
    filter/      # name globs, tag globs, age, last-pull-time predicates
    route/       # source-repo -> {account, region, dest-repo-name} resolver
    plan/        # build a MigrationPlan: list of (source-ref, dest-ref) jobs
    run/         # worker pool that executes a plan with retries/backoff
    state/       # job state store (interface; backends: in-memory, DynamoDB, Postgres)
    metrics/     # Prometheus collectors shared by both products
```

## Core types (sketch)

```go
type ImageRef struct {
    Registry   string // host[:port]
    Repository string // e.g. "team-foo/api"
    Reference  string // tag or digest
}

type Job struct {
    ID       string    // stable hash of (source ref, dest ref)
    Source   ImageRef
    Dest     ImageRef
    DestAccount string // AWS account ID
    DestRegion  string
    Filters     []string // names of filters that admitted this job (for audit)
}

type JobResult struct {
    Job        Job
    Status     Status // Pending | Skipped | InProgress | Succeeded | Failed
    Bytes      int64
    Duration   time.Duration
    Err        error
    AttemptNum int
}
```

## Filters

Each filter is a `func(candidate) (bool, reason string)` so we can record *why* an image was skipped.

| Filter | Source of truth | Notes |
| --- | --- | --- |
| Repository name pattern | source registry catalog | Glob and regex; allow include + exclude lists |
| Tag pattern | per-repo `tags/list` | Glob and regex |
| Image age (last pushed) | manifest config `created` field | Threshold in days; skip older than N |
| Last pull time | **Distribution access logs** (CloudWatch Logs or S3) | Distribution does not expose per-image last-pull natively, and its `/metrics` endpoint only has HTTP-level counters (`registry_http_requests_total{handler, method, code}`) — no per-tag/digest timestamps. v1 parses pull events from the registry's structured access logs. Log destination and format are a deployment prerequisite, confirmed with the registry owner. If the access log pipeline is unavailable, this filter degrades to "no signal — admit all" with a warning. |

## Routing (multi-account ECR)

Routing is the rule that maps a source repo to a destination ECR registry. v1 supports a YAML rules file:

```yaml
# routes.yaml
default:
  account: "111111111111"
  region:  "us-west-2"
  dest_repo_template: "{source_repo}"  # keeps the path

rules:
  - match: "team-payments/*"
    account: "222222222222"
    region:  "us-east-1"
  - match: "infra/*"
    account: "333333333333"
    region:  "us-west-2"
    dest_repo_template: "platform/{source_repo}"
```

Rules are evaluated top-to-bottom; first match wins; falls back to `default`. This file is hot-reloadable so the self-service product picks up new team onboarding without a restart.

## Auth

The engine takes its source and destination keychains as **inputs**, not as configuration it owns. This is what lets the operator (bulk) and the self-service service share the engine while authenticating completely differently.

### Source keychain

- **Operator (bulk):** holds a single bearer token (or basic auth) from a Kubernetes Secret. All catalog/tag/manifest/blob calls use it.
- **Self-service:** holds a per-user, short-lived **registry token** obtained via Distribution's [token authentication spec](https://distribution.github.io/distribution/spec/auth/token/). The keychain knows how to handle 401s from the source: parse `WWW-Authenticate`, exchange the user's OIDC token at the configured token service, cache the resulting registry token until shortly before `expires_in`, retry.

The engine itself has no opinion about which form is in use — it sees an `authn.Authenticator` and uses it.

### Destination keychain (ECR)

- **Operator (bulk):** the keychain is built once per destination account from the operator pod's base AWS credentials (EKS Pod Identity). For each destination account:
  1. `sts:AssumeRole` into a per-account `image-mover` role (the only IAM permission the operator pod's base role holds).
  2. `ecr:GetAuthorizationToken` with the assumed-role credentials.
  3. Cache the 12-hour token; refresh before expiry.
- **Self-service:** the keychain is built per-request from the **user's** OIDC token. For each destination account:
  1. `sts:AssumeRoleWithWebIdentity` against the per-account `image-mover-self-service-user` role, using the user's OIDC token as the `WebIdentityToken` and the user's `sub` as `RoleSessionName`. ECR will enforce IAM against this user-bound session.
  2. `ecr:GetAuthorizationToken` with those user-bound credentials.
  3. Cache the resulting token for the lifetime of the request only — do not share across users.
- The destination registry endpoint (`<account>.dkr.ecr.<region>.amazonaws.com`) is built from the route resolver's account/region — no static config.

The credential-helper [amazon-ecr-credential-helper](https://github.com/awslabs/amazon-ecr-credential-helper) is **not used**; the AWS SDK already has the credentials we need in both modes.

## ECR create-on-push + repo templates

We rely on ECR's [repository creation templates](https://docs.aws.amazon.com/AmazonECR/latest/userguide/repository-creation-templates.html) configured **once per destination account, out-of-band** (e.g., by the platform Terraform). The engine never calls `CreateRepository`; the first push of a previously-unknown repo triggers ECR to create it with the encryption, scan, lifecycle, and tag settings from the template.

This is a deployment prerequisite, not a runtime concern. The engine will surface a clear error if a push fails because no template matched the namespace.

## Associated artifacts (signatures, SBOMs, attestations)

A `crane copy` of an image manifest copies **only** that manifest and its layers. Cosign signatures, SBOMs, in-toto attestations, SLSA provenance, and any other OCI 1.1 referrers are **separate manifests** with their own digests; they are not transitively pulled in. The engine must discover and copy them explicitly, otherwise verification breaks after migration.

### Discovery

For every image job, after copying the image itself, the engine asks the source registry: *"what artifacts reference this digest?"* It tries two mechanisms in order:

1. **OCI Referrers API** (`GET /v2/<repo>/referrers/<digest>`) — the OCI 1.1 standard. Returns an image index of all manifests with `subject.digest == <digest>`. This is the preferred path. Distribution v3.0+ supports it natively; older Distribution versions (v2.x) do not.
2. **Cosign tag-scheme fallback** — for each known suffix, HEAD `<repo>:sha256-<hex>.<suffix>`:
   - `.sig` — cosign signatures
   - `.sbom` — SBOMs (older cosign convention)
   - `.att` — in-toto attestations
   This is what cosign itself falls back to when Referrers isn't available, so it's compatible with any image signed by cosign against a v2 Distribution registry.

Both mechanisms are tried; results are unioned and deduplicated by digest. If the source supports neither (very old registry), the engine logs a warning and proceeds with image-only migration — the operator must be told.

### Copy

For each discovered referrer:

1. HEAD the destination at the corresponding location (Referrers API on the destination, or the equivalent `sha256-<hex>.<suffix>` tag).
2. If absent, copy the referrer manifest and its blobs the same way we copy any other manifest. Crane's `remote.Write`/`remote.Put` handles arbitrary OCI manifests, not just images.
3. Preserve the `subject` field on referrers exactly so the relationship to the (now-copied) image is intact.

### Destination compatibility

ECR supports the OCI Referrers API as of late 2024. The destination side always uses Referrers; only the source side may need the tag-scheme fallback.

### Job model

Referrers are not separate top-level `Job`s — they're tracked as **child operations** of the parent image `Job`. The parent job's `JobResult` records:

```go
type JobResult struct {
    // ...
    ReferrersFound    int
    ReferrersCopied   int
    ReferrersSkipped  int    // already present at destination
    ReferrersFailed   int
}
```

A parent job is only `Succeeded` if the image and all its referrers reached terminal success. A failed referrer copy fails the parent job (with retries), so signatures don't silently get left behind.

### Filtering

Referrers are **not** subject to the user's tag/age/last-pull filters — those filters select *which images to migrate*, and once an image is selected, its proofs of provenance go with it. There is one engine-level toggle, `migrate_referrers: true` (default true), that operators can disable for debugging or for explicitly stripping signatures (rare; document the security implications when used).

## Idempotency

Before copying, the engine does a **manifest digest HEAD** on the destination. If the digest already exists for the target reference, the job is marked `Skipped (already-present)`. This is what makes the engine safe to re-run, and is the basis for "resumable" bulk runs.

## State store

- `state.Store` interface with `Put(JobResult)`, `Get(jobID)`, `List(filter)`.
- v1 backends:
  - **In-memory** — for `image-mover-bulk` short runs and tests.
  - **DynamoDB** — for long-running bulk runs and for self-service (shared audit log across pods).

## Concurrency model

- Bounded worker pool; default 16 workers.
- Per-destination-account rate limiter (token bucket) to stay under ECR API quotas (default: 10 push starts/sec, configurable).
- Per-source rate limiter to keep from melting the Distribution registry.
- Layer-level dedup is delegated to crane — it already mounts cross-repo blobs when source/dest support it, so re-migrating images that share base layers is fast.

## Observability

Prometheus metrics exposed by both products:

- `image_mover_jobs_total{status, dest_account}`
- `image_mover_bytes_copied_total{dest_account}`
- `image_mover_job_duration_seconds` (histogram)
- `image_mover_filter_skipped_total{filter}`
- `image_mover_destination_auth_refresh_total{account, result}`
- `image_mover_referrers_total{kind, status}` — `kind` ∈ {`signature`, `sbom`, `attestation`, `other`}, `status` ∈ {`copied`, `skipped`, `failed`}
- `image_mover_referrer_discovery_total{method}` — `method` ∈ {`referrers_api`, `tag_scheme`, `none`}

Structured JSON logs at the engine level; one log line per job transition.
