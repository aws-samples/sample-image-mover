#!/usr/bin/env bash
#
# Top-level smoke driver. Sequences:
#   1. cleanup (start fresh)
#   2. seed
#   3. run-bulk (migrates everything seeded; the basic happy-path scenario)
#   4. scenario-referrers (cosign-signed image)
#   5. scenario-resumability (kill-mid-flight)
#   6. cleanup (unless --keep)
#
# Each step writes a row to the markdown report. Final exit code is non-zero
# if any scenario failed.
#
# Flags:
#   --keep            don't run the trailing cleanup
#   --skip-cleanup    don't run the leading cleanup
#   --skip-seed       skip seeding (assumes images already pushed)
#   --skip-referrers  skip the cosign scenario (use when cosign isn't installed)
#   --skip-resume     skip the resumability scenario

set -euo pipefail

DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=common.sh
source "${DIR}/common.sh"

KEEP=0
SKIP_CLEANUP=0
SKIP_SEED=0
SKIP_REFERRERS=0
SKIP_RESUME=0

for arg in "$@"; do
  case "${arg}" in
    --keep)            KEEP=1 ;;
    --skip-cleanup)    SKIP_CLEANUP=1 ;;
    --skip-seed)       SKIP_SEED=1 ;;
    --skip-referrers)  SKIP_REFERRERS=1 ;;
    --skip-resume)     SKIP_RESUME=1 ;;
    -h|--help)
      grep '^#' "$0" | sed 's/^# \{0,1\}//' | head -n 30
      exit 0
      ;;
    *) fail "unknown flag: ${arg}" ;;
  esac
done

require_tools kubectl crane curl lsof aws jq
require_kubectl_context
require_aws_creds

report_init "image-mover smoke run"

overall="PASS"

run_step() {
  local name="$1" script="$2"
  shift 2
  log "── ${name} ──"
  if ! "${script}" "$@"; then
    overall="FAIL"
  fi
}

# ---------------------------------------------------------------------------

if (( SKIP_CLEANUP == 0 )); then
  run_step "cleanup-pre" "${DIR}/cleanup.sh"
fi

if (( SKIP_SEED == 0 )); then
  run_step "seed" "${DIR}/seed.sh"
fi

run_step "run-bulk" "${DIR}/run-bulk.sh" "smoke-bulk-$(date +%s)"

if (( SKIP_REFERRERS == 0 )); then
  if command -v cosign >/dev/null 2>&1; then
    run_step "referrers" "${DIR}/scenario-referrers.sh"
  else
    warn "cosign not installed; skipping referrers scenario"
    report_row "referrers" "SKIP" 0 "cosign not installed"
  fi
fi

if (( SKIP_RESUME == 0 )); then
  run_step "resumability" "${DIR}/scenario-resumability.sh"
fi

if (( KEEP == 0 )); then
  run_step "cleanup-post" "${DIR}/cleanup.sh"
fi

report_finalize "${overall}"

if [[ "${overall}" == "PASS" ]]; then
  ok "all smoke scenarios passed"
  exit 0
else
  warn "one or more scenarios failed; see ${SMOKE_REPORT}"
  exit 1
fi
