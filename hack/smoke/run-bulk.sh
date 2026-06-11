#!/usr/bin/env bash
#
# Submit a MigrationRun, watch it to terminal phase, verify destination ECR
# repos exist + the summary artifact landed in S3, append a row to the smoke
# report.
#
# Args:
#   $1  migration_id (also used as the CR name; required)
#
# Env:
#   EXPECTED_PHASE        Succeeded | Failed (default: Succeeded)
#   EXPECTED_PLANNED      integer; 0 means "any non-zero" (default: 0)
#   MIGRATION_TIMEOUT     seconds to wait for terminal phase (default: 600)

set -euo pipefail

DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=common.sh
source "${DIR}/common.sh"

migration_id="${1:?migration_id required}"
: "${EXPECTED_PHASE:=Succeeded}"
: "${EXPECTED_PLANNED:=0}"
: "${MIGRATION_TIMEOUT:=600}"

require_tools kubectl aws jq

scenario_name="run-bulk:${migration_id}"
start_ts="$(now)"

# ---------------------------------------------------------------------------
# Render the MigrationRun on the fly so we can vary migrationId per scenario
# without editing config/samples in place.

manifest="$(mktemp)"
trap 'rm -f "${manifest}"' EXIT

cat > "${manifest}" <<EOF
apiVersion: imagemover.example.com/v1alpha1
kind: MigrationRun
metadata:
  name: ${migration_id}
  namespace: ${OPERATOR_NAMESPACE}
spec:
  migrationId: ${migration_id}
  source:
    url: http://${DISTRIBUTION_RELEASE}.${DISTRIBUTION_NAMESPACE}.svc.cluster.local:5000
    authSecretRef:
      name: source-creds
      namespace: ${OPERATOR_NAMESPACE}
  routesConfigMapRef:
    name: image-mover-routes
    namespace: ${OPERATOR_NAMESPACE}
  filters:
    includeRepos:
      - "${TEST_REPO_PREFIX}/*"
  concurrency:
    workers: 4
    # Cap the per-account push rate well below the worker count so the
    # rate-limiter is exercised end-to-end. With burst = max(1, rate/2) = 1,
    # 4 workers will measurably stall on this — image_mover_rate_limited_total
    # should be > 0 when we scrape /metrics after the run finishes.
    perDestAccountPushesPerSec: 2
  retries:
    maxAttempts: 3
    backoff: exponential
    initialDelay: 5s
    maxDelay: 60s
EOF

# ---------------------------------------------------------------------------
# Apply (replacing any prior CR with the same name) and watch.

migrationrun_delete "${migration_id}"
migrationrun_apply "${manifest}"

log "waiting for ${migration_id} to reach terminal phase (timeout ${MIGRATION_TIMEOUT}s)"
phase="$(migrationrun_wait_terminal "${migration_id}" "${MIGRATION_TIMEOUT}" || true)"
status_json="$(migrationrun_status_json "${migration_id}")"

planned="$(echo "${status_json}" | jq -r '.totals.planned // 0')"
succeeded="$(echo "${status_json}" | jq -r '.totals.succeeded // 0')"
failed="$(echo "${status_json}" | jq -r '.totals.failed // 0')"
skipped="$(echo "${status_json}" | jq -r '.totals.skipped // 0')"
artifact="$(echo "${status_json}" | jq -r '.summaryArtifactURL // ""')"

duration="$(elapsed "${start_ts}")"
notes="phase=${phase} planned=${planned} ok=${succeeded} skip=${skipped} fail=${failed}"

# ---------------------------------------------------------------------------
# Verification gates.

result="PASS"

if [[ "${phase}" != "${EXPECTED_PHASE}" ]]; then
  warn "phase=${phase}, expected ${EXPECTED_PHASE}"
  result="FAIL"
fi

if (( EXPECTED_PLANNED > 0 )) && (( planned != EXPECTED_PLANNED )); then
  warn "planned=${planned}, expected ${EXPECTED_PLANNED}"
  result="FAIL"
elif (( EXPECTED_PLANNED == 0 )) && (( planned == 0 )); then
  warn "planned=0 (no jobs picked up — seed missing or filter wrong?)"
  result="FAIL"
fi

if [[ "${EXPECTED_PHASE}" == "Succeeded" ]] && (( succeeded == 0 )); then
  warn "no jobs Succeeded"
  result="FAIL"
fi

# Verify the summary artifact actually exists in S3.
if [[ -n "${artifact}" ]]; then
  if s3_summary_get "${migration_id}" >/dev/null 2>&1; then
    ok "summary artifact reachable: ${artifact}"
  else
    warn "summaryArtifactURL set but s3 cp failed: ${artifact}"
    result="FAIL"
  fi
else
  warn "no summaryArtifactURL on the CR (S3 upload disabled or failed silently?)"
fi

# Soft signal that the per-destination-account push limiter engaged.
#
# We can't easily scrape image_mover_rate_limited_total from the smoke host:
# the operator's /metrics endpoint is HTTPS + SubjectAccessReview-protected,
# which would require either an in-cluster scrape pod or a SA token with
# system:auth-delegator. Lightweight stand-in: with
# perDestAccountPushesPerSec=2 (burst = max(1, rate/2) = 1), a 12-image bulk
# run can't terminate faster than (planned-1)/2 seconds even with infinite
# workers. If we beat that floor, the limiter probably isn't being honored.
#
# This is a *report-only* observation. We don't flip the result to FAIL on
# it because elapsed time depends on external network latency to ECR/S3.
if [[ "${EXPECTED_PHASE}" == "Succeeded" ]] && (( succeeded > 0 )); then
  rate_limit_floor_ms=$(( (succeeded - 1) * 500 ))
  duration_ms=$(( duration * 1000 ))
  if (( duration_ms < rate_limit_floor_ms )); then
    warn "rate-limit observation: elapsed ${duration}s < expected floor ~$((rate_limit_floor_ms / 1000))s for ${succeeded} jobs at perDestAccountPushesPerSec=2 — limiter may not be wired in this build (check operator image version)"
  else
    ok "rate-limit observation: elapsed ${duration}s ≥ expected floor ~$((rate_limit_floor_ms / 1000))s for ${succeeded} jobs (limiter appears active)"
  fi
fi

# Verify at least one destination ECR repo exists.
if [[ "${EXPECTED_PHASE}" == "Succeeded" ]]; then
  found_any=0
  while IFS= read -r repo; do
    [[ -z "${repo}" ]] && continue
    if ecr_repo_exists "${repo}"; then
      found_any=1
    fi
  done < <(echo "${status_json}" \
            | jq -r '.summaryArtifactURL' \
            | xargs -I{} aws s3 cp {} - 2>/dev/null \
            | jq -r '.jobs[].dest.repository' 2>/dev/null \
            | sort -u || true)
  if (( found_any == 0 )); then
    warn "couldn't enumerate dest repos (summary artifact unreachable?)"
  fi
fi

# ---------------------------------------------------------------------------
# Report.

if [[ "${result}" == "PASS" ]]; then
  ok "${scenario_name}: ${notes}"
else
  warn "${scenario_name}: ${notes}"
fi

# Append to the report only if it's been initialized (all.sh does init;
# direct invocations of run-bulk.sh skip the table row).
if [[ -f "${SMOKE_REPORT}" ]]; then
  report_row "${scenario_name}" "${result}" "${duration}" "${notes}"
fi

[[ "${result}" == "PASS" ]] || exit 1
