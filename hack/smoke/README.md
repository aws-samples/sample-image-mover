# hack/smoke — end-to-end smoke tests

Bash scenarios that drive a real, deployed image-mover stack against live AWS
and a real EKS cluster. Each scenario writes a row to a markdown report at
`/tmp/image-mover-smoke-report.md`; the driver (`all.sh`) sequences them and
reports overall pass/fail.

These tests are **not** unit tests. They make real AWS API calls, push real
images to a real registry, kill real pods. They expect prerequisites to be in
place — see "Before you run" below.

## Layout

```
hack/smoke/
  common.sh                  shared helpers (config, port-forward, crane, kubectl, report)
  seed.sh                    push test images into Distribution
  run-bulk.sh                submit a MigrationRun, wait, verify
  scenario-referrers.sh      cosign-sign an image, migrate, verify signature lands
  scenario-resumability.sh   kill operator pod mid-run, verify resumability
  scenario-comprehensive.sh  cross-sample: multi-arch + cosign sig + oras SBOM +
                             multi-tag/backdated repo, run through tag/age/repo/
                             min-pull filters (needs cosign + oras)
  scenario-longrun.sh        one long, paced migration for watching live metrics
  cleanup.sh                 tear down ECR repos, DDB rows, S3 artifacts, CRs
                             (LEAVES source images unless WIPE_SOURCE=1)
  all.sh                     drive every scenario in order
  README.md                  this file
```

## Before you run

1. **Cluster + AWS resources provisioned.** Walk through the seven-step smoke
   flow in the root README at least once so you know the operator and
   Distribution charts are installed and Pod Identity associations exist.
2. **Local tools.** `kubectl crane curl lsof jq awscli`. For the referrers
   scenario, also `cosign` (`brew install cosign`).
3. **kubectl context.** Pointed at the cluster running the operator. The
   scripts will refuse if `kubectl get ns image-mover` fails.
4. **AWS creds.** `aws sts get-caller-identity` must succeed against the
   target account. Default account is `820537372947`; override with
   `AWS_ACCOUNT=...`.
5. **No port-forward already running** on the configured port (default
   5000). The scripts manage their own; another process on the port
   causes them to bail. macOS AirPlay holds 5000 on some releases —
   set `DISTRIBUTION_PORT_FORWARD=5050` (or any free port) to dodge it.

## Running

From the repo root:

```sh
# Run everything.
make smoke

# Or one scenario at a time:
make smoke-seed
make smoke-bulk
make smoke-referrers
make smoke-resumability
make smoke-comprehensive   # multi-arch + signatures + SBOMs + filters
make smoke-longrun         # long paced run for watching live dashboard metrics

# Tear down the smoke RESULTS (ECR, DDB, S3, CRs). Source images in
# Distribution are LEFT IN PLACE so re-runs skip re-seeding.
make smoke-cleanup
# Also delete the seeded source images:
make smoke-cleanup WIPE_SOURCE=1
```

Direct invocation works too:

```sh
hack/smoke/all.sh                    # full run
hack/smoke/all.sh --keep             # skip trailing cleanup
hack/smoke/all.sh --skip-referrers   # skip cosign scenario
```

## Scenarios

### `seed.sh`

Pushes a configurable mix of test images into Distribution under the
`smoke/*` prefix:

- 2 public images (multi-layer, exercises real-shape OCI manifests):
  `gcr.io/distroless/static:nonroot` and `alpine:3.19`.
- N synthetic single-layer images (default 10) of 2-32 KiB each.

Configurable: `SYNTHETIC_COUNT=20`, `SKIP_PUBLIC=1`.

### `run-bulk.sh`

Submits a `MigrationRun` that filters on `smoke/*`, waits for terminal
phase, and verifies:

- `status.phase == Succeeded`.
- `status.totals.planned > 0`.
- `status.totals.succeeded > 0`.
- `status.summaryArtifactURL` resolves to a real S3 object.

The CR sets `concurrency.perDestAccountPushesPerSec: 2` so the
per-destination-account rate limiter has to engage during the run. After
the run finishes the script logs an observation comparing elapsed time to
the floor implied by the cap (`(succeeded - 1) / 2` seconds). This is a
soft signal — a run that beats the floor probably means the operator
binary in-cluster predates the rate limiter, but external network
variance can also explain it, so the scenario doesn't fail on it.

Used as a building block by `all.sh`; can be invoked directly with a
migration_id arg.

### `scenario-referrers.sh`

Exercises both signing and SBOM attachment paths:

1. Push one synthetic image to `smoke/signed:v1`.
2. Sign it with cosign (ephemeral keypair, no Rekor upload).
3. Attach an SPDX SBOM via `oras attach` (the modern OCI 1.1 referrer flow).
4. Verify the source registry has at least one referrer reachable via the
   OCI 1.1 fallback tag, the legacy cosign tag scheme, or the Referrers API.
5. Run a migration filtered to that one repo.
6. Verify the JobResult's referrer counters in the S3 summary:
   `referrers_found >= 2`, `referrers_copied == referrers_found`,
   `referrers_failed == 0`.
7. Verify the destination ECR repo `platform/smoke/signed` contains
   ≥3 artifacts (parent + signature + SBOM).

### `scenario-resumability.sh`

1. Seed N synthetic images (default 50) under `smoke/resume/*`.
2. Submit a MigrationRun with `workers: 1`.
3. Poll for `status.phase == Running`, then `kubectl delete pod` on the
   operator with `--grace-period=0 --force`. (Earlier we waited for
   `succeeded > 0`, but small synthetic images finish so quickly the polling
   loop misses the in-progress window. Killing on Phase=Running is reachable
   the instant dispatch begins, which gives us a much wider catch window.)
4. Wait for the new operator pod to come up (the Deployment respawns it)
   and reconcile the run to `Succeeded`.
5. Verify final totals: `succeeded == planned`, `failed == 0`.
6. Sanity-check DynamoDB row count under the resume prefix matches `planned`
   (no double-recording, no lost rows).

In `--execution-mode=scaleout` the operator pod doesn't run the engine
itself; the worker Job + pods do. Killing the operator pod still
exercises the resumability story — the new operator pod re-attaches
to the running Job via the snapshot loop, and workers continue
claiming and completing jobs throughout — but the property under
test is "operator restart does not lose progress" rather than
"engine resumability skips Succeeded jobs." Both are valid restart
scenarios.

### `cleanup.sh`

Idempotent teardown:

- Deletes every `MigrationRun` whose name starts with `smoke-`.
- Deletes every per-run scaleout `Job` and worker-runconfig
  `ConfigMap` carrying the operator's component label (the K8s
  `TTLSecondsAfterFinished=3600` would GC these eventually; cleanup
  forces immediate removal so the next run starts with empty
  watches).
- Deletes every ECR repo under the destination prefix (`smoke/*`).
- Deletes every DynamoDB row whose `id` begins with `manifest:`.
- Deletes every S3 object under `image-mover/smoke-*`.
- **Source images in Distribution are LEFT IN PLACE by default** so
  repeated runs don't have to re-seed (seeding is the slow step). Set
  `WIPE_SOURCE=1` to also delete the source-side `smoke/*` images
  (best-effort; requires `storage.delete.enabled=true` on the
  distribution chart, then a targeted S3-prefix delete to clear the
  now-empty catalog entries).

Safe to run when most of those resources don't exist — missing items are
silently skipped.

## Configuration

Every script reads `common.sh` for defaults. Override any of these via env:

| Env var | Default | Notes |
|---|---|---|
| `AWS_ACCOUNT` | `820537372947` | |
| `AWS_REGION` | `us-east-2` | |
| `OPERATOR_NAMESPACE` | `image-mover` | |
| `DISTRIBUTION_NAMESPACE` | `registry` | |
| `DISTRIBUTION_RELEASE` | `distribution` | Helm release name. |
| `DISTRIBUTION_USERNAME` | (auto) | Auto-loaded from the in-cluster `source-creds` Secret in `OPERATOR_NAMESPACE`. Falls back to `alice` if kubectl can't reach the cluster. |
| `DISTRIBUTION_PASSWORD` | (auto) | Same; falls back to `s3cret`. |
| `DISTRIBUTION_PORT_FORWARD` | `5000` | Local port for the kubectl port-forward to Distribution. Override (e.g. `5050`) when port 5000 is held by macOS AirPlay. |
| `STATE_TABLE` | `image-mover-state` | DynamoDB table. |
| `SUMMARY_BUCKET` | `platform-image-mover-summaries-dev-${AWS_ACCOUNT}` | |
| `TEST_REPO_PREFIX` | `smoke` | Source-side prefix for test images. |
| `ECR_DEST_PREFIX` | `platform/smoke` | Destination prefix (`platform/` is added by the routes.yaml rule). |
| `WIPE_SOURCE` | `0` | `cleanup.sh` only: set `1` to also delete the seeded source images from Distribution. Default leaves them so re-runs skip re-seeding. |
| `SMOKE_REPORT` | `/tmp/image-mover-smoke-report.md` | |

## Reading the report

`/tmp/image-mover-smoke-report.md` looks like this after a full run:

```markdown
# image-mover smoke run

Run started: 2026-05-20T22:00:00Z
Account: 820537372947
Region: us-east-2

| Scenario | Result | Duration | Notes |
|---|---|---|---|
| run-bulk:smoke-bulk-1747776000 | PASS | 18s | phase=Succeeded planned=12 ok=12 skip=0 fail=0 |
| referrers | PASS | 24s | planned=1 ok=1 refs_found=1 refs_copied=1 |
| resumability | PASS | 47s | planned=20 ok=20 fail=0 ddb_rows=20 killed_at=8/20 |

Run finished: 2026-05-20T22:01:30Z
Overall: PASS
```

A `FAIL` row will print the same notes column with the value that didn't
match expectations. The script's stderr also prints the failure verbatim,
so check the terminal output too.

## When things break

- **`port 5000 already in use`** — kill any stale `kubectl port-forward` or
  Lens connection. macOS AirPlay also holds 5000 on some releases — set
  `DISTRIBUTION_PORT_FORWARD=5050` (or any free port) to dodge it. The
  helper now prints the listener listing on collision so you can see who
  the holder is.
- **`401 Unauthorized` from crane** — the htpasswd password in your
  `DISTRIBUTION_PASSWORD` env doesn't match what's installed in the
  chart. The default loader pulls creds from the in-cluster
  `source-creds` Secret; this only happens when kubectl can't reach
  the cluster and you didn't set the env vars yourself.
- **Resumability scenario says `never observed an in-progress window`** —
  too few images or too many workers; the run finishes before the script
  can interrupt it. Bump `RESUME_IMAGE_COUNT` or lower the spec.concurrency
  in `scenario-resumability.sh`.
- **Referrers scenario fails with `referrers_found=0`** — Distribution v3
  did sign correctly but didn't expose the artifact. Check it with
  `crane manifest --insecure localhost:5000/smoke/signed:sha256-<hex>.sig`.
