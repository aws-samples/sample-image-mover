#!/usr/bin/env bash
#
# Seed Distribution with a configurable mix of test images.
#
# Default seed shape:
#   - 2 public images (multi-layer; exercise OCI manifest handling).
#   - 10 synthetic single-layer images under smoke/* (exercise concurrency).
#
# Override via env:
#   SYNTHETIC_COUNT   number of smoke/synthetic-N images to push (default 10)
#   SKIP_PUBLIC=1     skip the public-image copy step (faster, no internet needed)
#
# Idempotent: re-running pushes the same tags and overwrites existing manifests.

set -euo pipefail

DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=common.sh
source "${DIR}/common.sh"

: "${SYNTHETIC_COUNT:=10}"
: "${SKIP_PUBLIC:=0}"

require_tools kubectl crane curl lsof
require_kubectl_context

start_port_forward
crane_login

pushed=0

if [[ "${SKIP_PUBLIC}" != "1" ]]; then
  # Two public images that exercise different shapes:
  #   - distroless/static: tiny, single-layer-ish; OCI manifest at source.
  #   - alpine:3.19:       multi-layer, multi-platform index — `crane copy`
  #                        flattens to the host platform.
  crane_copy_public gcr.io/distroless/static:nonroot \
    "${TEST_REPO_PREFIX}/distroless-static" v1
  pushed=$((pushed + 1))

  crane_copy_public alpine:3.19 \
    "${TEST_REPO_PREFIX}/alpine" "3.19"
  pushed=$((pushed + 1))
fi

# Synthetic single-layer images. Sized 2-32 KiB so the bulk count finishes fast.
for i in $(seq 1 "${SYNTHETIC_COUNT}"); do
  size=$(( (RANDOM % 16 + 1) * 2048 ))      # 2 KiB .. 32 KiB
  crane_push_synthetic \
    "${TEST_REPO_PREFIX}/synthetic-$(printf '%02d' "$i")" \
    v1 \
    "${size}"
  pushed=$((pushed + 1))
done

ok "seeded ${pushed} images under ${TEST_REPO_PREFIX}/"

log "current catalog under ${TEST_REPO_PREFIX}/:"
crane catalog --insecure "localhost:${DISTRIBUTION_PORT_FORWARD}" \
  | grep "^${TEST_REPO_PREFIX}/" \
  | sed 's/^/    /' >&2 || true
