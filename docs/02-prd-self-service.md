# PRD — `image-mover-self-service`

**Status:** Draft v0.1
**Owner:** Platform / Container Registry team
**Last updated:** 2026-05-19

> Read [`00-overview.md`](00-overview.md) and [`03-shared-engine.md`](03-shared-engine.md) first. This PRD assumes the shared engine, multi-account ECR routing, and crane-as-library copy mechanism are already understood. ECR auth in this product is **not** Pod Identity — it is `sts:AssumeRoleWithWebIdentity` against the user's OIDC token, so ECR enforces IAM against the user (see §6.2.3). Where this product overlaps with `image-mover-bulk`, it reuses the same engine library — there is no duplicate engine.

---

## 1. Summary

`image-mover-self-service` is a long-lived Go service on EKS that lets application developers **search the source Distribution registry, pick a repository (and tags), and migrate it to the appropriate ECR private registry themselves**, without filing a ticket or pinging the platform team.

It exists because, after the bulk cutover ([`01-prd-bulk-migration.md`](01-prd-bulk-migration.md)), there will be a long tail: stragglers, newly created repos, repos excluded from bulk filters, and one-offs. We do not want every one of those to require platform-team intervention.

**Architecture:** the service is a long-lived Go application that runs the shared engine library **in-process**, using AWS credentials derived from each user's OIDC token. It does **not** go through the `image-mover-operator` / `MigrationRun` CRD path used by bulk. See [`03-shared-engine.md`](03-shared-engine.md) for the engine and [`00-overview.md`](00-overview.md) for why the copy paths diverge.

**Authorization:** the service performs **no authz of its own**. The source (Distribution) and destination (ECR) registries are the gate:
- The source registry uses OAuth/OIDC bearer tokens; users get a short-lived registry token derived from their corporate OIDC identity, and the source enforces what they can see/pull.
- ECR uses IAM; the service calls `sts:AssumeRoleWithWebIdentity` with the user's OIDC token to obtain user-bound AWS credentials, and ECR enforces IAM against those.

What the service contributes is **plumbing, not policy**: token exchange, search/UI ergonomics, audit, status streaming. If the user can pull from the source and push to the destination with their own creds, the migration succeeds. If not, the registry refuses and the service surfaces the error.

## 2. Goals

| # | Goal |
| --- | --- |
| G1 | Let an authenticated, authorized developer migrate a source repo to ECR in under 2 minutes of clicking "Migrate". |
| G2 | Reuse the shared engine library — no parallel implementations of routing, auth, copying, or filtering. (The operator is bulk-only; this service runs the engine in-process.) |
| G3 | Provide search UX over the source registry, scoped to repos the user is authorized to see. |
| G4 | Maintain a complete audit log: who migrated what, when, to which account, with what outcome. |
| G5 | Run continuously alongside (and after) `image-mover-bulk` without conflict. |
| G6 | Carry over signatures, SBOMs, and attestations for every migrated image — same engine behavior as bulk. |
| G7 | Defer all authorization to the source and destination registries; carry no policy in this codebase. |

## 3. Non-goals

- Approval workflows. The source registry decides what a user can pull; ECR/IAM decides what they can push. No human approver in the loop.
- Bulk migration via the UI. Anything bigger than "a handful of repos" should be a `image-mover-bulk` run.
- Mutating images. The service copies images byte-for-byte.
- Driving destination repository creation. ECR's create-on-push + repository creation templates do that.
- **Owning authorization policy.** The service evaluates *no* authz logic itself. Policy lives in (a) Distribution's token-service config and (b) AWS IAM trust/permission policies on the per-account roles users assume.
- **Reusing the operator + `MigrationRun` CRD path.** That path runs with the operator's identity; it cannot enforce ECR IAM against the *user's* identity. Self-service runs the shared engine library in-process instead.

## 4. Users and primary use cases

**Primary user:** Application developer who needs an image they own (or depend on) available in ECR.

**Use cases:**

1. **Find and migrate** — search the source registry by name, see matching repos and tags, click Migrate, watch live progress.
2. **Migrate latest only** — common case: "give me `:latest` in ECR right now".
3. **Migrate a specific tag set** — semver tags, or "all tags matching `release-*`".
4. **Re-migrate after upstream change** — same repo, new tag pushed upstream; user comes back and migrates the new tag.
5. **Check status of past migrations** — "did my migration last Tuesday actually succeed?"

## 5. User stories

- *As a developer*, I can log in with my SSO identity and search the source registry for `payments` — and only see repos the source registry shows me with my own credentials.
- *As a developer*, I can see tags the source returns for me, see which are already in ECR, and pick the ones I want.
- *As a developer*, when the source or ECR denies me I see the underlying error (e.g., "ECR AccessDenied: not authorized to push to repository `team-foo/api`") so I know where to request access.
- *As a developer*, I can click Migrate and watch a live progress indicator until it succeeds or fails.
- *As a developer*, I get a clear destination ECR pull URL when the migration completes (`<account>.dkr.ecr.<region>.amazonaws.com/<repo>:<tag>`).
- *As a developer*, I can view my own recent migrations and their outcomes — but not other people's.
- *As a platform engineer*, I can view all migrations via an admin endpoint for audit and incident response.
- *As a security reviewer*, I can trace every migration from corporate identity → source registry token → AWS STS session → ECR push (CloudTrail will show the assumed-role session name = user's `sub`).
- *As a platform engineer*, I can disable the service quickly (e.g., during a security incident) without redeploying — by flipping a feature flag in config.

## 6. Functional requirements

### 6.1 Interface

A REST API plus a minimal embedded web UI (HTMX-first; see §9 open question 4) served from the same Go binary. The API is the contract; the UI is a thin client and the API can also back a future CLI. Rationale and the alternatives considered are in [Appendix A](#appendix-a-interface-evaluation).

### 6.2 Authentication and authorization

The service is an **identity proxy**: it accepts the user's corporate OIDC token, exchanges it for the credentials each registry expects, and issues registry calls on the user's behalf. It does not store user secrets and it does not evaluate authorization policy.

#### 6.2.1 User authentication to the service

- **Protocol:** OIDC against the corporate IdP. Service validates ID tokens; no server-side session DB.
- **Required claims:** `sub` (stable user ID), `email`. Other claims (groups, team, etc.) are not interpreted by the service but are recorded on the audit trail and may be required by IAM trust policies (see 6.2.3).
- **IdP details TBD:** issuer URL, JWKS endpoint, and claim names are filled in during M0 with the IdP team. If the corporate IdP is SAML-only, an OIDC-fronting bridge (e.g., Dex) is a prerequisite.
- **Token handling:** tokens arrive in `Authorization: Bearer <token>`. Service caches JWKS and re-fetches on key rotation.

#### 6.2.2 Source registry: OAuth/OIDC token-service flow

Distribution supports the [token authentication spec](https://distribution.github.io/distribution/spec/auth/token/): a registry client requests an action, gets a 401 with a `WWW-Authenticate: Bearer realm=...` pointing at a token service, presents an OAuth credential to that token service, and receives a short-lived registry token used as `Authorization: Bearer <registry_token>` for subsequent registry calls.

The self-service service implements this flow on the user's behalf:

1. Receive the user's corporate OIDC token from the API request.
2. On a 401 from the source registry, parse the `Bearer realm`, `service`, and `scope` parameters.
3. Exchange the user's OIDC token at the token service for a registry token covering the requested scope.
4. Cache the registry token (per user, per scope) until shortly before its `expires_in`; then refresh.
5. Use the registry token for `_catalog`, `tags/list`, manifest HEAD/GET, and blob GET on the user's behalf.

The source-registry catalog is **not** pre-cached across users in this model — a user only sees what the source returns to *them*. (This is a real change from the prior draft; see §6.4.)

**Open question for M0:** confirm the source's exact auth mechanism with the registry owner. The user identified it as OAuth/OIDC, which fits Distribution's token-service flow described here, but the concrete token service URL and required claims are not yet known. If the source instead requires basic auth, this design needs revisiting — pre-flighting with user creds is impossible without an OIDC bridge.

#### 6.2.3 Destination registry: AssumeRoleWithWebIdentity

For ECR, the service exchanges the user's OIDC token for short-lived AWS credentials *belonging to the user*, then asks ECR for a registry token under those credentials.

1. Receive the user's OIDC token.
2. Resolve the destination from the routing config: `(account, region, dest_repo)`.
3. Call `sts:AssumeRoleWithWebIdentity` with:
   - `WebIdentityToken`: the user's OIDC token.
   - `RoleArn`: a per-destination-account role like `arn:aws:iam::<account>:role/image-mover-self-service-user`. The role's trust policy gates on the corporate OIDC issuer + claim conditions (e.g., `groups: ["image-mover-users"]`).
   - `RoleSessionName`: the user's `sub`, so CloudTrail records who did each push.
4. Use the returned short-lived AWS credentials to call `ecr:GetAuthorizationToken` and obtain a registry token bound to that user-session.
5. Use that registry token for all push operations.

**Prerequisites this places on AWS configuration:**
- The corporate IdP must be registered as an **OIDC identity provider** in each destination AWS account.
- A `image-mover-self-service-user` role must exist in each destination account, with a trust policy that accepts tokens from that OIDC provider with whatever conditions the platform team requires, and a permissions policy that allows ECR push to the relevant repository namespaces.
- ECR enforces IAM permissions on the `BatchGetImage`/`InitiateLayerUpload`/`PutImage` calls — IAM policy on the user's role is what decides which repos they can push to.

This means **users with no IAM permission for a target repo cannot migrate to it, and the service does not need to know why** — ECR returns AccessDenied, the service surfaces it.

#### 6.2.4 What the service does *not* do

- **No app-level allow/deny lists.** Every search result, tag listing, and migration is whatever the registries return for the user.
- **No OPA, no Rego, no internal policy.** Policy lives in the Distribution token service config and in IAM.
- **No service-credential fallback.** If the user's token cannot be exchanged at the source token service, or `AssumeRoleWithWebIdentity` fails, the request fails. There is no "service credential" backup that would silently elevate.
- **No persistent storage of user OIDC tokens.** Tokens are held in memory for the duration of the request only. Registry tokens (short-lived, scoped) are cached briefly to avoid round-tripping the token service on every operation.

#### 6.2.5 Audit

Every request is recorded with:

- User `sub`, email, the full claim set at request time.
- Source registry token-service exchange result (success/failure, scope).
- `AssumeRoleWithWebIdentity` result (success/failure, assumed role ARN, session name).
- Migration outcome (per §6.7).

These give compliance a complete chain: corporate identity → source token → AWS session → ECR push, with timestamps.

### 6.3 REST API (sketch)

```
GET    /api/v1/source/repos?q=<query>&page_token=<...>
       -> issues _catalog with the user's source-registry token; returns whatever the source returns to that user
GET    /api/v1/source/repos/{repo}/tags?q=<query>
       -> issues tags/list with the user's source-registry token
GET    /api/v1/destination/preview?repo=<source-repo>
       -> { account, region, dest_repo, already_present_tags: [...] }
       -> the already_present check uses the user's assumed-role ECR token
POST   /api/v1/migrations
       body: { source_repo, tags: ["v1.2.3", "latest"] }
       -> { migration_id, status: "running" }
       -> performs AssumeRoleWithWebIdentity; on failure returns 403 with the AWS error
GET    /api/v1/migrations/{id}                 (caller's own only)
GET    /api/v1/migrations                      (caller's own only)
GET    /api/v1/migrations/{id}/events          (SSE stream of engine job state transitions)
GET    /api/v1/admin/migrations                (platform team; protected by Kubernetes RBAC + admin claim)
```

A 403 response always carries the upstream error string (token-service denial, IAM AccessDenied, etc.) so users can self-diagnose. The service translates these into plain-English UI messages where possible but never invents reasons it didn't observe.

### 6.4 Search UX

Because authorization happens at the source registry per user, the catalog **cannot** be pre-cached across users — what a given user can see is whatever the source returns to *their* token. Two practical implications:

- Each search call is a `_catalog` request issued with the user's source-registry token. Distribution paginates the catalog (`n=`, `last=` query params); the service streams pages until it has filled the requested result page or exhausted results.
- Substring/glob filtering happens **after** receiving the page, in the service. We push a generous page size (e.g., 1000) to the source to get reasonable substring-match throughput.
- A small **per-user, per-token-lifetime LRU** caches the catalog the user just fetched (TTL bounded by the registry token's `expires_in`). This avoids re-paginating from page 1 on every keystroke without sharing data across users.
- Tag listings are similarly per-user, on-demand.
- Tradeoff: search latency is higher than it would be with a global cache, especially for users whose source-registry token grants broad visibility (the catalog they get is large). If this becomes a problem, an option is to allow the platform team to pre-cache a *public-prefix* catalog (repos visible to everyone) — out of scope for v1.

### 6.5 Submission flow

1. User picks a repo and tags in the UI (or POSTs to `/api/v1/migrations`).
2. Service resolves the destination via the shared routing config: `(account, region, dest_repo)`.
3. Service exchanges the user's OIDC token at the source token service for a registry token (or refreshes a cached one) covering `pull` scope on `<source>/<repo>`.
4. Service calls `sts:AssumeRoleWithWebIdentity` against the destination account's `image-mover-self-service-user` role, scoped to a session named after the user's `sub`.
5. Service confirms with the user: "This will land in account `222...:us-east-1` as `team-payments/api`. Continue?" (Confirmation can be skipped via a UI checkbox for power users.)
6. On confirm, the service runs the shared engine library **in-process** with two keychains: source = user's registry token, destination = the assumed-role-derived ECR token. One job per requested tag. Each tag also carries its referrers (signatures, SBOMs, attestations).
7. The service immediately returns `migration_id`. The UI subscribes to SSE events; the service forwards engine job-state transitions live.
8. On completion, the UI shows the destination pull URL(s) and a count of associated artifacts that were carried over alongside the image.

If any step from 3–4 fails (token-service denial, AWS AccessDenied, expired OIDC token), the service returns 403 with the upstream error and the migration is not started.

### 6.6 Concurrency and isolation between users

- The service runs a **shared global worker pool** across all users. A per-user concurrency cap (default 4 in-flight jobs) prevents one user from starving others.
- Per-destination-account rate limiters from the shared engine apply, sized for self-service traffic alone. Bulk runs through the operator and may also push to the same accounts; the operator's per-account rate limiter and this service's per-account rate limiter are configured to add up to less than ECR's per-account quota. (We don't share a live limiter between the two processes; we partition the quota statically. Documented in the runbook.)
- Each user's pushes go through their own assumed-role session, so AWS-side rate limiting and quotas are also per-user where AWS enforces them.

### 6.7 State and audit

- Per-image engine state lives in the shared DynamoDB table (the engine writes it from this process for self-service migrations, the operator writes it for bulk). Job IDs are deterministic from `(source_ref, dest_ref)`, so cross-product idempotency is preserved.
- This service additionally writes a **request-level audit record** at request time, before any registry call, so denials and successes are both captured. Fields:
  - `request_id`, `user.sub`, `user.email`, `user.claims_snapshot`
  - `requested_repo`, `requested_tags`, `resolved_destination`
  - `source_token_exchange: { ok, scope, token_service_url, error_if_any }`
  - `assume_role: { ok, role_arn, session_name, sts_request_id, error_if_any }`
  - `migration_id` (null if the request was rejected before the engine started)
  - `outcome: requested|source_denied|aws_denied|started|<engine-final-status>`
  - Timestamps for each transition
- Records are immutable once terminal. Retention: 1 year via DynamoDB TTL.
- `GET /api/v1/migrations` returns only records where `user.sub == caller.sub`. The admin endpoint (`/api/v1/admin/migrations`) is gated by Kubernetes RBAC on the route + an admin claim in the OIDC token.

### 6.8 Failure handling

Engine-level failure classes (network, ECR throttling, missing creation template, etc.) are handled in-process by the shared engine — see [`01-prd-bulk-migration.md`](01-prd-bulk-migration.md) §6.7 for the same classification. Self-service-specific failure modes:

| Failure | Response |
| --- | --- |
| Invalid/expired user OIDC token | 401; user must reauthenticate. |
| Source token-service denies the user | 403 with the token-service error; migration not started. |
| `AssumeRoleWithWebIdentity` returns AccessDenied | 403 with the STS error (typically a trust-policy mismatch); migration not started. |
| ECR returns AccessDenied mid-push | Job marked Failed; UI shows "AWS denied push to `<repo>`: not authorized". User can request access from their team. |
| Source returns 401/403 mid-pull | Same — UI surfaces the source error. |
| Engine retry budget exhausted | Job Failed; user can click Retry to submit a new request (which redoes the token exchanges from scratch). |
| Per-user cap exceeded | 429 with retry-after. |

### 6.9 Observability

Engine metrics (shared engine §Observability) emitted in-process. Self-service-specific metrics:

- `image_mover_self_service_requests_total{action, outcome}` — `outcome` ∈ {`success`, `source_denied`, `aws_denied`, `engine_failed`, `error`}
- `image_mover_self_service_request_duration_seconds`
- `image_mover_self_service_active_users` (gauge of users with at least one in-flight migration)
- `image_mover_self_service_source_token_exchanges_total{result}`
- `image_mover_self_service_assume_role_total{account, result}`
- `image_mover_self_service_assume_role_latency_seconds{account}`

Audit events written to DynamoDB are also mirrored to the platform's central log pipeline (CloudWatch → S3) for compliance. Per-user `AssumeRoleWithWebIdentity` calls additionally appear in CloudTrail in the destination account, with `RoleSessionName == user.sub`, giving security an independent audit trail outside our system.

### 6.10 Feature flag / kill switch

A `ConfigMap` field `service.enabled: false` makes the service refuse new migrations with HTTP 503 and a clear message. Existing in-flight jobs continue to completion. This lets the platform team pause self-service quickly during incidents without taking the pod down.

### 6.11 Deployment

- Statically linked Go binary in a `scratch` (preferred) or distroless container.
- `Deployment` + `Service` + `Ingress` on EKS. Stateless; HPA on CPU and inflight-jobs gauge.
- TLS termination at the ingress; OIDC validation in-process.
- The pod itself has **minimal AWS permissions**: only `sts:AssumeRoleWithWebIdentity` on the per-account `image-mover-self-service-user` roles, plus DynamoDB read/write for the state and audit tables. It does **not** hold any `ecr:*` permissions of its own — those come from the assumed user-bound roles. This is the IAM expression of "no service-credential fallback".
- Routes ConfigMap and a Secret holding the source-registry token-service base URL are mounted into the pod. No long-lived registry credentials.

## 7. Non-functional requirements

| Area | Requirement |
| --- | --- |
| Latency | P95 search ≤200 ms; P95 migration submission ack ≤500 ms (the copy itself can take longer). |
| Availability | 99.5% during business hours; planned maintenance windows allowed off-hours. |
| Auth | All API endpoints require a valid OIDC ID token; no anonymous access. The service performs no authz of its own; the source registry's token service and AWS IAM are the gates. |
| Audit | Every request — successful, denied, or errored — is durably recorded with the OIDC claims, source token-exchange result, and STS assume-role result before any copy starts. |
| Multi-tenancy | One user's traffic cannot block another's beyond the configured per-user cap. |
| Compatibility | Same Distribution v2.8+ and ECR support as bulk. |

## 8. Success metrics

- **Time-to-migrate (P50):** ≤2 minutes from "Migrate" click to "in ECR" for a 200 MB image.
- **Tickets avoided:** Reduce manual ECR migration tickets to the platform team by ≥80% within 30 days of GA.
- **Failure transparency:** ≥95% of failed migrations show a user-actionable error in the UI without requiring a log dive.
- **Audit completeness:** 100% of migrations have a corresponding DynamoDB record with both the source token-exchange and STS assume-role results.
- **Identity end-to-endness:** 100% of ECR push operations performed by self-service appear in destination-account CloudTrail with `RoleSessionName` matching the user's `sub`. (Verified by sampling.)

## 9. Open questions

1. **Source registry auth — confirm exact mechanism.** User identified it as OAuth/OIDC; the design here assumes Distribution's [token authentication spec](https://distribution.github.io/distribution/spec/auth/token/) wired to an OIDC-aware token service. Confirm in M0:
   - Token service URL.
   - Whether the corporate OIDC ID token is accepted directly or whether an exchange (e.g., `urn:ietf:params:oauth:grant-type:token-exchange`) is required.
   - Required scopes (`pull`, `pull,push`, etc.).
   - Whether the source registry filters `_catalog` per token or returns the full catalog and gates only on per-repo operations. (Affects what users see in search.)
2. **OIDC provider details** — issuer URL, JWKS endpoint, claim names (esp. group/team membership and any required `aud`). Filled in during M0.
3. **AWS OIDC provider + per-account roles.** Each destination AWS account needs (a) the corporate IdP registered as an OIDC provider and (b) an `image-mover-self-service-user` role with a trust policy that accepts the right OIDC issuer/audience and a permissions policy granting ECR push. Coordinate with the AWS account owners.
4. **UI tech choice** — embedded HTMX vs. a small React SPA. Default: HTMX (fewer moving parts, no separate build), revisit if interaction complexity grows.
5. **Per-user concurrency cap value** — 4 is a guess; tune after first month of real usage.
6. **Search responsiveness** — without a global catalog cache, searches may be slow for users with broad source visibility. Quantify after M1; if it's a problem, consider a per-user catalog cache TTL longer than the registry token's `expires_in` (storing only repo *names*, not data) or a platform-team-curated public-prefix cache.
7. **Exposure** — default to cluster-internal + corporate VPN, since auth is OIDC. Confirm with security.
8. **Pre-submission template check** — should the service detect "this would land somewhere with no creation template" *before* submitting, and refuse with a helpful error? Recommended: yes, in v1, by HEAD-ing the destination once and inspecting the error.

## 10. Milestones

| Milestone | Scope |
| --- | --- |
| M0 — API skeleton + identity (1 wk) | OIDC token validation; source token-service exchange; `AssumeRoleWithWebIdentity`; verify with one source pull and one ECR push end-to-end as a real user. |
| M1 — Search + preview (1 wk) | `_catalog`/`tags/list` proxied with the user's source token; destination preview using assumed-role ECR creds. |
| M2 — Submit + run engine (1 wk) | POST /migrations runs the shared engine in-process with both keychains; SSE status; per-user concurrency cap. |
| M3 — Audit (0.5 wk) | Request-level audit records to DynamoDB; admin endpoint. |
| M4 — UI v1 (1 wk) | HTMX UI: search, pick tags, see destination preview, submit, watch progress, see registry-error reasons. |
| M5 — Hardening + GA (1 wk) | Kill switch, runbook, dashboards, security review (esp. of the trust policies on `image-mover-self-service-user` roles). |

## 11. Relationship to `image-mover-bulk` and `image-mover-operator`

- **Shared:** the engine **library** (`pkg/mover/...`), routing config, DynamoDB state table, source-registry client, copy + referrer logic, observability conventions.
- **Not shared:** the **invocation**. Bulk goes through the `image-mover-operator` controller using the operator's own AWS identity. Self-service runs the engine in-process using the user's identity (source registry token + STS assumed role). This split exists because end-to-end registry-enforced authz requires user creds to reach the registries — which the operator's reconciliation model can't preserve.
- **This service adds:** OIDC authentication; source token-service exchange; `AssumeRoleWithWebIdentity`; search UX with per-user visibility; the request-level audit record; the SSE status stream.
- **Bulk adds:** the `migration.yaml` → `MigrationRun` CR translation, plan-only dry-run, scheduled top-up CronJob.
- **Idempotency across products:** because both compute the same deterministic `Job.ID = sha256(source_ref + dest_ref)` and write to the same DynamoDB state table, a self-service migration of an image already migrated by bulk (or vice versa) is correctly detected and skipped.
- **Quota partitioning:** ECR per-account quota is split statically between the operator and this service via configured per-account rate limits. Documented in the runbook; revisit if either product is starved.
- **Sequencing:** ship the operator + `image-mover-bulk` together; `image-mover-self-service` follows once the engine library is battle-tested in-process.

## Appendix A — Interface evaluation

Considered during initial design; recorded here for context. Not load-bearing for the rest of the PRD.

| Option | Pro | Con |
| --- | --- | --- |
| **A. REST API only** | Smallest surface; CLI/UI clients can be added later. | Devs without tooling can't use it directly. |
| **B. REST API + thin web UI** | Search-and-click matches the spec. UI can be a single-page app served by the same Go process. | More work; needs auth in the browser. |
| **C. Kubernetes CRD + controller** | Declarative, GitOps-friendly. | Wrong shape for ad-hoc, interactive search; high friction for the common "I just want `:latest`" case. Also conflicts with the architectural requirement that the user's IAM identity reach ECR — a controller would push with its own identity. |

**Chosen: B.** The API is the contract; the UI is a thin client. Satisfies G1 and G3 directly, and the API can back a future CLI. Option C was ruled out specifically because end-to-end registry-enforced authz (the basis of §6.2) requires the user's credentials to perform the push — a controller-mediated flow can't preserve that.
