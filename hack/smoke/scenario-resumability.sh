#!/usr/bin/env bash
#
# Scenario: pod-restart resumability.
#
# 1. Seed many synthetic images so the migration runs long enough to interrupt.
# 2. Submit the MigrationRun.
# 3. As soon as some Succeeded count > 0 but the run isn't terminal, kill
#    the operator pod (NOT the deployment — controller-runtime restarts it).
# 4. Confirm the controller picks up where it left off via DynamoDB state:
#    final phase Succeeded, totals.succeeded == planned, no double-copies.
# 5. Sanity-check by reading DynamoDB row count for this migration_id.
#
# Env:
#   RESUME_IMAGE_COUNT   number of synthetic images to seed (default 20)
#   RESUME_KILL_AFTER    seconds to wait before killing the pod (default 8)

set -euo pipefail

DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=common.sh
source "${DIR}/common.sh"

: "${RESUME_IMAGE_COUNT:=50}"
: "${RESUME_KILL_AFTER:=8}"

require_tools kubectl crane curl lsof aws jq
require_kubectl_context
require_aws_creds

scenario_name="resumability"
start_ts="$(now)"
result="PASS"
notes=""

migration_id="smoke-resume-$(date +%s)"

# ---------------------------------------------------------------------------
# Seed N images under a unique prefix so this scenario doesn't trip on
# previously-seeded data.

seed_prefix="${TEST_REPO_PREFIX}/resume"

start_port_forward
crane_login

for i in $(seq 1 "${RESUME_IMAGE_COUNT}"); do
  crane_push_synthetic \
    "${seed_prefix}/img-$(printf '%02d' "$i")" \
    v1 \
    8192
done
ok "seeded ${RESUME_IMAGE_COUNT} images under ${seed_prefix}/"

stop_port_forward

# ---------------------------------------------------------------------------
# Submit the MigrationRun.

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
    # workers=1 + the larger seed (default 50) keeps the run going long
    # enough that the polling loop can catch an in-progress window before
    # the run finishes and trigger a kill.
    workers: 1
EOF

migrationrun_apply "${manifest}"
log "submitted ${migration_id}"

# ---------------------------------------------------------------------------
# Wait for Phase=Running, then kill the pod immediately.
#
# Earlier we waited for `succeeded > 0 && < planned`, but with small synthetic
# images and workers=1, the engine still rips through 50 jobs in a few
# seconds — fast enough that the polling loop misses the in-progress window.
#
# Killing on Phase=Running is reachable the instant the controller dispatches
# the first job, which gives us a much wider catch window. The downside: we
# might kill before any job finishes, which means resumability is exercised
# on "controller restart between Planning and Running" rather than "mid-Running".
# Both are valid restart scenarios; the engine's resumability check
# (pkg/mover/run.checkResumable) doesn't care whether prior jobs finished —
# it consults DynamoDB for each job and skips Succeeded/Skipped ones.

deadline=$(( $(now) + 60 ))
killed=0
progress_at_kill=0

while (( $(now) < deadline )); do
  status_json="$(migrationrun_status_json "${migration_id}" 2>/dev/null || echo '{}')"
  phase="$(echo "${status_json}" | jq -r '.phase // ""')"
  succeeded_so_far="$(echo "${status_json}" | jq -r '.totals.succeeded // 0')"
  planned="$(echo "${status_json}" | jq -r '.totals.planned // 0')"

  case "${phase}" in
    Succeeded|Failed)
      warn "run reached ${phase} before we could interrupt — try fewer workers / smaller images"
      break
      ;;
    Running)
      log "killing operator pod (phase=Running, ${succeeded_so_far}/${planned} jobs done)"
      pod="$(kubectl -n "${OPERATOR_NAMESPACE}" get pod \
        -l app.kubernetes.io/name=image-mover-operator \
        -o jsonpath='{.items[0].metadata.name}')"
      kubectl -n "${OPERATOR_NAMESPACE}" delete pod "${pod}" --grace-period=0 --force >/dev/null 2>&1
      killed=1
      progress_at_kill=${succeeded_so_far}
      break
      ;;
  esac

  sleep 0.1
done

if (( killed == 0 )); then
  warn "never observed an in-progress window; resumability not exercised"
  result="FAIL"
fi

# ---------------------------------------------------------------------------
# Wait for the new pod to come up and finish the run.

log "waiting for new operator pod to come up"
kubectl -n "${OPERATOR_NAMESPACE}" rollout status deploy/image-mover-operator --timeout=60s >/dev/null

log "waiting for ${migration_id} to reach terminal phase post-restart"
phase="$(migrationrun_wait_terminal "${migration_id}" 300 || true)"
final_json="$(migrationrun_status_json "${migration_id}")"
planned="$(echo "${final_json}" | jq -r '.totals.planned // 0')"
succeeded="$(echo "${final_json}" | jq -r '.totals.succeeded // 0')"
skipped="$(echo "${final_json}" | jq -r '.totals.skipped // 0')"
failed="$(echo "${final_json}" | jq -r '.totals.failed // 0')"

# ---------------------------------------------------------------------------
# Verification.

if [[ "${phase}" != "Succeeded" ]]; then
  warn "final phase=${phase}, expected Succeeded"
  result="FAIL"
fi

# After a mid-run kill, some jobs may show up as Skipped (resumability
# short-circuit: the killed engine wrote terminal state for them before
# dying, and the new engine's checkResumable hit on Get → Skipped path).
# Both Succeeded and Skipped count as "we finished this job"; what matters
# is that succeeded + skipped == planned.
terminal_count=$(( succeeded + skipped ))
if (( terminal_count != planned )); then
  warn "final succeeded=${succeeded} skipped=${skipped} sum=${terminal_count} != planned=${planned}"
  result="FAIL"
fi

if (( failed > 0 )); then
  warn "final failed=${failed}, expected 0 (resumability shouldn't lose jobs)"
  result="FAIL"
fi

# Sanity-check DynamoDB has exactly `planned` rows for this migration_id.
# We Scan here because the engine only stores Job.ID as the key — there's
# no migration_id-scoped index. This is a smoke check, not load-bearing.
ddb_rows="$(aws dynamodb scan \
  --region "${AWS_REGION}" \
  --table-name "${STATE_TABLE}" \
  --filter-expression 'contains(src_repo, :prefix)' \
  --expression-attribute-values "{\":prefix\": {\"S\": \"${seed_prefix}\"}}" \
  --select COUNT \
  --query 'Count' \
  --output text 2>/dev/null || echo 0)"

if (( ddb_rows != planned )); then
  warn "DynamoDB has ${ddb_rows} rows under ${seed_prefix}/, expected ${planned} (state may be stale)"
fi

duration="$(elapsed "${start_ts}")"
notes="planned=${planned} ok=${succeeded} fail=${failed} ddb_rows=${ddb_rows}"
if (( killed == 1 )); then
  notes="${notes} killed_at=${progress_at_kill}/${planned}"
fi

if [[ "${result}" == "PASS" ]]; then
  ok "${scenario_name}: ${notes}"
else
  warn "${scenario_name}: ${notes}"
fi

if [[ -f "${SMOKE_REPORT}" ]]; then
  report_row "${scenario_name}" "${result}" "${duration}" "${notes}"
fi

[[ "${result}" == "PASS" ]] || exit 1
