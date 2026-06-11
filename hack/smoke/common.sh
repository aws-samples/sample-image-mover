#!/usr/bin/env bash
#
# Shared bash helpers for hack/smoke/* scenarios.
# Sourced, not executed: `source "$(dirname "$0")/common.sh"`
#
# Conventions:
#   - Configuration via env vars, defaults baked in for the smoke account.
#   - All functions are idempotent where possible — re-running a scenario
#     after a partial failure shouldn't require manual cleanup.
#   - Output is human-readable on stdout/stderr; structured rows go to the
#     markdown report via report_*.

set -euo pipefail

# ---------------------------------------------------------------------------
# Configuration (all overrideable via env)

: "${AWS_ACCOUNT:=820537372947}"
: "${AWS_REGION:=us-east-2}"

: "${DISTRIBUTION_NAMESPACE:=registry}"
: "${DISTRIBUTION_RELEASE:=distribution}"
# Distribution credentials. We read the in-cluster source-creds Secret
# (the same one each MigrationRun.spec.source.authSecretRef points at)
# as the source of truth, so smoke matches whatever the operator is
# actually authenticating with. Falls back to the legacy alice/s3cret
# pair if the Secret is unavailable (kubectl unreachable, fresh cluster
# without it provisioned yet) so the script still self-documents its
# default expectations.
_smoke_secret_user="$(kubectl -n "${OPERATOR_NAMESPACE:-image-mover}" get secret \
  "${SOURCE_CREDS_SECRET:-source-creds}" \
  -o jsonpath='{.data.username}' 2>/dev/null | base64 -d 2>/dev/null || true)"
_smoke_secret_pass="$(kubectl -n "${OPERATOR_NAMESPACE:-image-mover}" get secret \
  "${SOURCE_CREDS_SECRET:-source-creds}" \
  -o jsonpath='{.data.password}' 2>/dev/null | base64 -d 2>/dev/null || true)"
: "${DISTRIBUTION_USERNAME:=${_smoke_secret_user:-alice}}"
: "${DISTRIBUTION_PASSWORD:=${_smoke_secret_pass:-s3cret}}"
unset _smoke_secret_user _smoke_secret_pass
: "${DISTRIBUTION_PORT_FORWARD:=5000}"

: "${OPERATOR_NAMESPACE:=image-mover}"
: "${SAMPLES_DIR:=$(cd "$(dirname "${BASH_SOURCE[0]}")/../../config/samples" && pwd)}"

: "${STATE_TABLE:=image-mover-state}"
: "${SUMMARY_BUCKET:=platform-image-mover-summaries-dev-${AWS_ACCOUNT}}"

# Test images are always pushed under these prefixes so cleanup is targeted.
: "${TEST_REPO_PREFIX:=smoke}"
# ECR_DEST_PREFIX must match the destination repo prefix the routes.yaml
# rules produce for TEST_REPO_PREFIX. config/samples/routes.yaml only
# prepends "platform/" to "infra/*" — everything else (including smoke/*)
# falls through to the default rule which keeps the path 1:1. So for the
# default TEST_REPO_PREFIX=smoke, the dest is also smoke/.
: "${ECR_DEST_PREFIX:=${TEST_REPO_PREFIX}}"

# Markdown report path. all.sh sets this; individual scripts append.
: "${SMOKE_REPORT:=/tmp/image-mover-smoke-report.md}"

# ---------------------------------------------------------------------------
# Logging

c_red()    { printf '\033[31m%s\033[0m' "$*"; }
c_green()  { printf '\033[32m%s\033[0m' "$*"; }
c_yellow() { printf '\033[33m%s\033[0m' "$*"; }
c_blue()   { printf '\033[34m%s\033[0m' "$*"; }

log()    { printf '%s %s\n' "$(c_blue '==>')" "$*" >&2; }
ok()     { printf '%s %s\n' "$(c_green ' ✓')" "$*" >&2; }
warn()   { printf '%s %s\n' "$(c_yellow ' ⚠')" "$*" >&2; }
fail()   { printf '%s %s\n' "$(c_red ' ✗')" "$*" >&2; exit 1; }

# ---------------------------------------------------------------------------
# Prereq checks

require_tool() {
  command -v "$1" >/dev/null 2>&1 || fail "missing required tool: $1"
}

require_tools() {
  for t in "$@"; do require_tool "$t"; done
}

require_kubectl_context() {
  kubectl get ns "${OPERATOR_NAMESPACE}" >/dev/null 2>&1 \
    || fail "kubectl can't see namespace ${OPERATOR_NAMESPACE} — check your kubeconfig"
}

require_aws_creds() {
  aws sts get-caller-identity --region "${AWS_REGION}" >/dev/null 2>&1 \
    || fail "AWS creds not configured (run 'aws sts get-caller-identity' to debug)"
}

# ---------------------------------------------------------------------------
# Port-forward lifecycle
#
# Distribution is exposed in-cluster as a ClusterIP Service; from the laptop
# we need a port-forward. We run it with `kubectl port-forward` (NOT Lens,
# which wraps the connection in HTTPS). The PID is tracked so cleanup_pf
# always kills it, even on script failure.

PF_PID=""
PF_LOG=""

start_port_forward() {
  local port="${1:-${DISTRIBUTION_PORT_FORWARD}}"

  # Bail early if something else is on the port. macOS users: port 5000
  # is AirPlay Receiver on some macOS releases — set
  # DISTRIBUTION_PORT_FORWARD=5050 (or any free port) to avoid the
  # collision.
  if lsof -nP -iTCP:"${port}" -sTCP:LISTEN >/dev/null 2>&1; then
    log "port ${port} is in use; current listeners:"
    lsof -nP -iTCP:"${port}" -sTCP:LISTEN >&2 || true
    fail "port ${port} already in use; kill the existing process or set DISTRIBUTION_PORT_FORWARD=<other>"
  fi

  PF_LOG="$(mktemp -t image-mover-pf.XXXXXX)"
  log "starting port-forward to svc/${DISTRIBUTION_RELEASE} on :${port} (kubectl stderr → ${PF_LOG})"
  kubectl -n "${DISTRIBUTION_NAMESPACE}" port-forward \
    "svc/${DISTRIBUTION_RELEASE}" "${port}:5000" >"${PF_LOG}" 2>&1 &
  PF_PID=$!

  # Wait up to ~15s for it to be reachable (cold-pulled distribution
  # pods on a fresh node can take several seconds; previous 5s budget
  # was too tight after Auto Mode node provisioning).
  local attempts=60
  while ((attempts-- > 0)); do
    # If kubectl died, surface its stderr immediately instead of
    # spinning the rest of the budget against a closed forward.
    if ! kill -0 "${PF_PID}" 2>/dev/null; then
      log "kubectl port-forward exited early; stderr:"
      [[ -s "${PF_LOG}" ]] && cat "${PF_LOG}" >&2 || true
      fail "kubectl port-forward died before becoming reachable"
    fi
    if curl -sf -u "${DISTRIBUTION_USERNAME}:${DISTRIBUTION_PASSWORD}" \
        "http://localhost:${port}/v2/" >/dev/null 2>&1; then
      ok "port-forward ready"
      return 0
    fi
    sleep 0.25
  done
  log "port-forward never became reachable; kubectl stderr:"
  [[ -s "${PF_LOG}" ]] && cat "${PF_LOG}" >&2 || true
  fail "port-forward never became reachable on :${port}"
}

stop_port_forward() {
  if [[ -n "${PF_PID}" ]] && kill -0 "${PF_PID}" 2>/dev/null; then
    kill "${PF_PID}" 2>/dev/null || true
    wait "${PF_PID}" 2>/dev/null || true
  fi
  PF_PID=""
  if [[ -n "${PF_LOG}" && -f "${PF_LOG}" ]]; then
    rm -f "${PF_LOG}" || true
  fi
  PF_LOG=""
}

# Trap so port-forwards die even on script error.
# Callers that need a different EXIT trap should chain.
trap 'stop_port_forward' EXIT

# ---------------------------------------------------------------------------
# crane wrappers
#
# Distribution requires basic auth, and the chart uses plain HTTP via the
# port-forward — crane's --insecure flag allows the plain-HTTP response.

crane_login() {
  local port="${1:-${DISTRIBUTION_PORT_FORWARD}}"
  crane auth login "localhost:${port}" \
    -u "${DISTRIBUTION_USERNAME}" \
    -p "${DISTRIBUTION_PASSWORD}" >/dev/null
}

# crane_copy_public src_ref repo tag — copy a public image into Distribution.
crane_copy_public() {
  local src="$1" repo="$2" tag="$3"
  local port="${DISTRIBUTION_PORT_FORWARD}"
  log "copying ${src} → localhost:${port}/${repo}:${tag}"
  crane copy --insecure "${src}" "localhost:${port}/${repo}:${tag}"
}

# crane_push_synthetic repo tag size_bytes — build & push a tiny single-layer
# image with `size_bytes` of random content. Used for bulk-count scenarios
# where image content doesn't matter.
crane_push_synthetic() {
  local repo="$1" tag="$2" size="${3:-2048}"
  local port="${DISTRIBUTION_PORT_FORWARD}"
  local tmp
  tmp="$(mktemp -d)"
  trap 'rm -rf "${tmp}"' RETURN

  # Generate a random tarball as the image's single layer.
  dd if=/dev/urandom of="${tmp}/payload.bin" bs="${size}" count=1 status=none
  tar -C "${tmp}" -cf "${tmp}/layer.tar" payload.bin

  log "pushing synthetic ${repo}:${tag} (${size}B)"
  # `crane append` builds an image atop scratch and pushes in one shot.
  crane append \
    --new_layer "${tmp}/layer.tar" \
    --new_tag "localhost:${port}/${repo}:${tag}" \
    --insecure >/dev/null

  # Backfill config metadata. Scratch-based images leave architecture
  # and os empty and the config's created timestamp at the Go zero-value
  # (year-0001), so registry browsers (joxit, dashboard) render them as
  # "unknown/unknown" with a 2000-year-old date.
  #
  # We do this in two passes:
  #   1. crane mutate --set-platform   → writes architecture/os.
  #      (mutate has no --created-at flag in this release.)
  #   2. crane edit config             → patches the config JSON's
  #      `created` and `history[].created` fields, which is what every
  #      browser-side UI actually displays.
  local ref="localhost:${port}/${repo}:${tag}"
  local now
  now="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
  crane mutate --insecure --set-platform linux/amd64 -t "${ref}" "${ref}" >/dev/null
  crane config --insecure "${ref}" \
    | jq --arg t "${now}" '.created = $t | .history = [{"created": $t, "created_by": "smoke seed"}]' \
    | crane edit config --insecure -t "${ref}" "${ref}" >/dev/null
}

# crane_push_synthetic_dated repo tag created_iso [size_bytes] — like
# crane_push_synthetic but stamps the config's `created` field with an
# explicit ISO-8601 timestamp instead of "now". Used to exercise the
# maxAgeDays filter, which reads the config blob's `created` field
# (pkg/mover/plan reads img.ConfigFile().Created). Backdate a tag and
# the planner will treat it as that old.
crane_push_synthetic_dated() {
  local repo="$1" tag="$2" created="$3" size="${4:-2048}"
  local port="${DISTRIBUTION_PORT_FORWARD}"
  local tmp
  tmp="$(mktemp -d)"
  trap 'rm -rf "${tmp}"' RETURN

  dd if=/dev/urandom of="${tmp}/payload.bin" bs="${size}" count=1 status=none
  tar -C "${tmp}" -cf "${tmp}/layer.tar" payload.bin

  log "pushing synthetic ${repo}:${tag} (created=${created})"
  crane append \
    --new_layer "${tmp}/layer.tar" \
    --new_tag "localhost:${port}/${repo}:${tag}" \
    --insecure >/dev/null

  local ref="localhost:${port}/${repo}:${tag}"
  crane mutate --insecure --set-platform linux/amd64 -t "${ref}" "${ref}" >/dev/null
  crane config --insecure "${ref}" \
    | jq --arg t "${created}" '.created = $t | .history = [{"created": $t, "created_by": "smoke seed (dated)"}]' \
    | crane edit config --insecure -t "${ref}" "${ref}" >/dev/null
}

# ---------------------------------------------------------------------------
# MigrationRun lifecycle

migrationrun_apply() {
  local manifest="$1"
  kubectl apply -f "${manifest}"
}

# migrationrun_wait_terminal name [timeout_sec=300] — block until the named
# CR reaches Succeeded / Failed. Returns the final phase via stdout.
migrationrun_wait_terminal() {
  local name="$1" timeout="${2:-300}"
  local deadline=$(( $(date +%s) + timeout ))
  local phase=""

  while (( $(date +%s) < deadline )); do
    phase="$(kubectl -n "${OPERATOR_NAMESPACE}" get migrationrun "${name}" \
      -o jsonpath='{.status.phase}' 2>/dev/null || true)"
    case "${phase}" in
      Succeeded|Failed)
        echo "${phase}"
        return 0
        ;;
    esac
    sleep 2
  done
  echo "Timeout"
  return 1
}

migrationrun_status_json() {
  local name="$1"
  kubectl -n "${OPERATOR_NAMESPACE}" get migrationrun "${name}" -o jsonpath='{.status}'
}

migrationrun_delete() {
  local name="$1"
  kubectl -n "${OPERATOR_NAMESPACE}" delete migrationrun "${name}" --ignore-not-found=true
}

# ---------------------------------------------------------------------------
# Verification helpers

ecr_repo_exists() {
  local repo="$1"
  aws ecr describe-repositories \
    --region "${AWS_REGION}" \
    --repository-names "${repo}" >/dev/null 2>&1
}

ecr_image_count() {
  local repo="$1"
  aws ecr describe-images \
    --region "${AWS_REGION}" \
    --repository-name "${repo}" \
    --query 'length(imageDetails)' \
    --output text 2>/dev/null || echo 0
}

s3_summary_get() {
  local migration_id="$1"
  aws s3 cp \
    "s3://${SUMMARY_BUCKET}/image-mover/${migration_id}/summary.json" - 2>/dev/null
}

# ---------------------------------------------------------------------------
# Markdown report
#
# Each scenario script appends a row. all.sh writes the header + a final
# pass/fail summary.

report_init() {
  local title="${1:-image-mover smoke test}"
  cat > "${SMOKE_REPORT}" <<EOF
# ${title}

Run started: $(date -u +'%Y-%m-%dT%H:%M:%SZ')
Account: ${AWS_ACCOUNT}
Region: ${AWS_REGION}

| Scenario | Result | Duration | Notes |
|---|---|---|---|
EOF
}

# report_row scenario result duration_sec notes
report_row() {
  local scenario="$1" result="$2" duration="$3" notes="$4"
  printf '| %s | %s | %ss | %s |\n' \
    "${scenario}" "${result}" "${duration}" "${notes}" \
    >> "${SMOKE_REPORT}"
}

report_finalize() {
  local result="$1"
  cat >> "${SMOKE_REPORT}" <<EOF

Run finished: $(date -u +'%Y-%m-%dT%H:%M:%SZ')
Overall: ${result}
EOF
  log "report written to ${SMOKE_REPORT}"
}

# ---------------------------------------------------------------------------
# Stopwatch (used by every scenario)

now() { date +%s; }
elapsed() { local start="$1"; echo $(( $(now) - start )); }
