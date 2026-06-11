#!/usr/bin/env bash
#
# Scenario: long in-flight run for metrics validation.
#
# Purpose: generate a migration that stays Running for ~10 minutes so
# job metrics visibly accumulate across multiple Prometheus scrape
# intervals (the pushgateway is scraped every 60s). Unlike the other
# scenarios this one does NOT kill pods or clean up — it seeds, submits,
# and hands control back so you can watch the dashboard live.
#
# Why it runs long: workers=1 + perDestAccountPushesPerSec=1 paces the
# single worker to ~1 job/sec against the one destination account, so
# LONGRUN_IMAGE_COUNT images take roughly that many seconds to drain.
#
# Env:
#   LONGRUN_IMAGE_COUNT   synthetic images to seed (default 120 ≈ 8-10 min
#                         run at the observed ~4-5s/job wall, workers=1)
#   LONGRUN_WORKERS       worker parallelism (default 1; raise to go faster)
#   LONGRUN_PUSHES_PER_SEC per-dest-account push rate (default 1)
#   SKIP_SEED=1           reuse images already under smoke/longrun/
#
# Seeding is serial and slow (~5s/image: 3 crane round-trips each over
# the port-forward). We do NOT parallelize it — concurrent pushes
# through a single `kubectl port-forward` deadlock the forward. At 120
# images, budget ~10 min for the seed before the run even starts.
#
# After it returns, watch the run in the dashboard:
#   kubectl -n image-mover-dashboard port-forward svc/image-mover-dashboard 8080:8080
#   open http://localhost:8080  → click the smoke-longrun-* run

set -euo pipefail

DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=common.sh
source "${DIR}/common.sh"

: "${LONGRUN_IMAGE_COUNT:=120}"
: "${LONGRUN_WORKERS:=1}"
: "${LONGRUN_PUSHES_PER_SEC:=1}"
: "${SKIP_SEED:=0}"

require_tools kubectl crane curl lsof aws jq
require_kubectl_context
require_aws_creds

migration_id="smoke-longrun-$(date +%s)"
seed_prefix="${TEST_REPO_PREFIX}/longrun"

# ---------------------------------------------------------------------------
# Seed N synthetic images under smoke/longrun/.

if [[ "${SKIP_SEED}" != "1" ]]; then
  start_port_forward
  crane_login
  log "seeding ${LONGRUN_IMAGE_COUNT} synthetic images under ${seed_prefix}/ (serial; ~5s each)"
  for i in $(seq 1 "${LONGRUN_IMAGE_COUNT}"); do
    crane_push_synthetic \
      "${seed_prefix}/img-$(printf '%03d' "$i")" \
      v1 \
      4096
    if (( i % 20 == 0 )); then
      log "  seeded ${i}/${LONGRUN_IMAGE_COUNT}"
    fi
  done
  ok "seeded ${LONGRUN_IMAGE_COUNT} images under ${seed_prefix}/"
  stop_port_forward
else
  log "SKIP_SEED=1 — reusing existing images under ${seed_prefix}/"
fi

# ---------------------------------------------------------------------------
# Pre-clean the destination so the run does real work.
#
# Two things make a re-run short-circuit instead of copying:
#   1. ECR already holds the images — the copier's HEAD-on-destination
#      check skips layers that are already present.
#   2. DynamoDB holds Succeeded JobResult rows from a prior run — the
#      planner's resumability fast path marks those jobs terminal.
# We clear both for the longrun dest prefix so this run pushes for real
# (and therefore generates fresh, moving job metrics).

dest_prefix="${ECR_DEST_PREFIX}/longrun"

log "deleting ECR repos under ${dest_prefix}/ so the run re-pushes"
while IFS= read -r repo; do
  [[ -z "${repo}" ]] && continue
  aws ecr delete-repository --region "${AWS_REGION}" \
    --repository-name "${repo}" --force >/dev/null 2>&1 || true
done < <(
  # Field is repositories[].repositoryName — there is no top-level
  # `repositoryNames`; the old query matched nothing and silently
  # deleted no repos, so runs skipped everything already in ECR.
  aws ecr describe-repositories --region "${AWS_REGION}" \
    --query "repositories[?starts_with(repositoryName, '${dest_prefix}/')].repositoryName" \
    --output text 2>/dev/null | tr '\t' '\n' || true
)

log "clearing DynamoDB rows for ${dest_prefix}/ (job results) + this migration"
dd_ids="$(aws dynamodb scan --region "${AWS_REGION}" --table-name "${STATE_TABLE}" \
  --filter-expression 'contains(dst_repo, :p)' \
  --expression-attribute-values "{\":p\": {\"S\": \"${dest_prefix}/\"}}" \
  --query 'Items[].id.S' --output text 2>/dev/null | tr '\t' '\n' || true)"
for id in ${dd_ids}; do
  [[ -z "${id}" ]] && continue
  aws dynamodb delete-item --region "${AWS_REGION}" --table-name "${STATE_TABLE}" \
    --key "{\"id\": {\"S\": \"${id}\"}}" >/dev/null 2>&1 || true
done
ok "destination pre-cleaned ($(echo "${dd_ids}" | grep -c . ) state rows removed)"

# ---------------------------------------------------------------------------
# Submit the MigrationRun, scoped to smoke/longrun/* only.

migrationrun_delete "${migration_id}"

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
      - "${seed_prefix}/*"
  concurrency:
    workers: ${LONGRUN_WORKERS}
    perDestAccountPushesPerSec: ${LONGRUN_PUSHES_PER_SEC}
  retries:
    maxAttempts: 3
    backoff: exponential
    initialDelay: 5s
    maxDelay: 60s
EOF

migrationrun_apply "${manifest}"
ok "submitted ${migration_id} (${LONGRUN_IMAGE_COUNT} images, workers=${LONGRUN_WORKERS}, ${LONGRUN_PUSHES_PER_SEC}/s)"

cat >&2 <<MSG

  ──────────────────────────────────────────────────────────────────
  Run is now in-flight. Watch metrics climb in the dashboard:

    kubectl -n image-mover-dashboard port-forward \\
      svc/image-mover-dashboard 8080:8080

    open http://localhost:8080   → click ${migration_id}

  Or follow phase/totals from the CLI:

    watch -n5 'kubectl -n ${OPERATOR_NAMESPACE} get migrationrun ${migration_id} \\
      -o jsonpath="{.status.phase} ok={.status.totals.succeeded} \\
      skip={.status.totals.skipped} fail={.status.totals.failed} \\
      inflight={.status.totals.inProgress}{\"\\n\"}"'

  Clean up when done:
    make smoke-cleanup     # wipes everything under smoke/
  ──────────────────────────────────────────────────────────────────
MSG
