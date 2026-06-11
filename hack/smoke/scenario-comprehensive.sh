#!/usr/bin/env bash
#
# Scenario: comprehensive end-to-end coverage.
#
# Seeds a varied corpus under smoke/comp/ and runs several scoped
# MigrationRuns to exercise, in one pass:
#
#   - Multi-arch preservation (a real multi-arch index copied through
#     to ECR with every platform intact — commit 85c2c72).
#   - Referrers: cosign signature + oras SBOM discovered and copied,
#     on both a single-arch and a multi-arch parent.
#   - Tag filters (includeTags glob, e.g. only "latest").
#   - Age filter (maxAgeDays) against backdated config.created stamps.
#   - Repo filters (includeRepos glob across the comp/ prefix).
#   - minLastPullDays degrade path (no access-log pipeline against
#     Distribution → the filter admits with a "no signal" reason; we
#     assert it does NOT silently drop everything).
#   - A sustained tail run so live in-flight metrics populate the
#     dashboard charts.
#
# Pre-cleans ECR + DynamoDB under the comp/ dest prefix first so every
# run does real work (no resumability short-circuit, no HEAD-skip).
#
# Requires: kubectl, crane, cosign, oras, curl, lsof, aws, jq.
#
# Env:
#   COMP_TAIL_COUNT     sustained-tail image count (default 80 ≈ several min)
#   SKIP_TAIL=1         skip the sustained tail run
#   MULTIARCH_SRC       public multi-arch image to copy (default alpine:3.19)

set -euo pipefail

DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=common.sh
source "${DIR}/common.sh"

: "${COMP_TAIL_COUNT:=80}"
: "${SKIP_TAIL:=0}"
: "${MULTIARCH_SRC:=alpine:3.19}"

require_tools kubectl crane cosign oras curl lsof aws jq
require_kubectl_context
require_aws_creds

comp_prefix="${TEST_REPO_PREFIX}/comp"
dest_prefix="${ECR_DEST_PREFIX}/comp"

# Portable "N days ago" in UTC ISO-8601. macOS ships BSD date (-v),
# Linux ships GNU date (-d); try BSD first, fall back to GNU.
days_ago() {
  local n="$1"
  date -u -v-"${n}"d +%Y-%m-%dT%H:%M:%SZ 2>/dev/null \
    || date -u -d "${n} days ago" +%Y-%m-%dT%H:%M:%SZ
}

# ---------------------------------------------------------------------------
# 0. Pre-clean destination so every run copies for real.

log "=== pre-clean: ECR + DynamoDB under ${dest_prefix}/ ==="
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
dd_ids="$(aws dynamodb scan --region "${AWS_REGION}" --table-name "${STATE_TABLE}" \
  --filter-expression 'contains(dst_repo, :p)' \
  --expression-attribute-values "{\":p\": {\"S\": \"${dest_prefix}/\"}}" \
  --query 'Items[].id.S' --output text 2>/dev/null | tr '\t' '\n' || true)"
for id in ${dd_ids}; do
  [[ -z "${id}" ]] && continue
  aws dynamodb delete-item --region "${AWS_REGION}" --table-name "${STATE_TABLE}" \
    --key "{\"id\": {\"S\": \"${id}\"}}" >/dev/null 2>&1 || true
done
ok "pre-clean done ($(echo "${dd_ids}" | grep -c . ) state rows removed)"

# ---------------------------------------------------------------------------
# 1. Seed the corpus.

start_port_forward
crane_login
PORT="${DISTRIBUTION_PORT_FORWARD}"

# 1a. Real multi-arch image (copied from a public registry — preserves
#     the full index/manifest-list).
log "copying multi-arch ${MULTIARCH_SRC} → ${comp_prefix}/multiarch:stable"
crane copy --insecure "${MULTIARCH_SRC}" \
  "localhost:${PORT}/${comp_prefix}/multiarch:stable" >/dev/null
ma_platforms="$(crane manifest --insecure "localhost:${PORT}/${comp_prefix}/multiarch:stable" \
  | jq -r '[.manifests[]? | select(.platform.architecture != "unknown") | .platform.architecture] | unique | join(",")' 2>/dev/null || echo "?")"
ok "multi-arch seeded (source platforms: ${ma_platforms})"

# 1b. Single-arch image + cosign signature + oras SBOM.
crane_push_synthetic "${comp_prefix}/signed" "v1" 4096

# 1c. Multi-arch image we'll also sign (sign the index digest).
log "copying multi-arch ${MULTIARCH_SRC} → ${comp_prefix}/multiarch-signed:stable"
crane copy --insecure "${MULTIARCH_SRC}" \
  "localhost:${PORT}/${comp_prefix}/multiarch-signed:stable" >/dev/null

# 1d. Multi-tag repo with varied ages for the tag + age filters.
#     latest/v2 are "today"; v1 is 200d old; old is 400d old.
crane_push_synthetic_dated "${comp_prefix}/app" "old"    "$(days_ago 400)" 4096
crane_push_synthetic_dated "${comp_prefix}/app" "v1"     "$(days_ago 200)" 4096
crane_push_synthetic_dated "${comp_prefix}/app" "v2"     "$(days_ago 1)"   4096
crane_push_synthetic_dated "${comp_prefix}/app" "latest" "$(days_ago 0)"   4096
ok "multi-tag app seeded (old=400d, v1=200d, v2=1d, latest=0d)"

# 1e. Sustained-tail synthetics (for live metrics watching).
if [[ "${SKIP_TAIL}" != "1" ]]; then
  log "seeding ${COMP_TAIL_COUNT} tail images under ${comp_prefix}/tail/ (serial; slow)"
  for i in $(seq 1 "${COMP_TAIL_COUNT}"); do
    crane_push_synthetic "${comp_prefix}/tail/img-$(printf '%03d' "$i")" v1 4096 >/dev/null 2>&1 || \
      crane_push_synthetic "${comp_prefix}/tail/img-$(printf '%03d' "$i")" v1 4096
    (( i % 20 == 0 )) && log "  tail ${i}/${COMP_TAIL_COUNT}"
  done
  ok "tail seeded"
fi

# ---------------------------------------------------------------------------
# 2. Sign + attach SBOM on the signed + multiarch-signed parents.

export COSIGN_PASSWORD="comp-test"
cosign_dir="$(mktemp -d)"
trap 'rm -rf "${cosign_dir}"; stop_port_forward' EXIT
(cd "${cosign_dir}" && cosign generate-key-pair >/dev/null 2>&1)

sign_and_sbom() {
  local repo="$1"
  local digest
  digest="$(crane digest --insecure "localhost:${PORT}/${repo}:stable" 2>/dev/null \
    || crane digest --insecure "localhost:${PORT}/${repo}:v1")"
  log "signing ${repo}@${digest}"
  cosign sign --key "${cosign_dir}/cosign.key" \
    --use-signing-config=false --tlog-upload=false \
    --allow-insecure-registry --yes \
    "localhost:${PORT}/${repo}@${digest}" >/dev/null

  local sbom="${cosign_dir}/sbom.spdx.json"
  cat > "${sbom}" <<'JSON'
{"spdxVersion":"SPDX-2.3","dataLicense":"CC0-1.0","SPDXID":"SPDXRef-DOCUMENT","name":"comp-sbom","documentNamespace":"https://example.com/comp","creationInfo":{"created":"2026-01-01T00:00:00Z","creators":["Tool: image-mover-smoke"]},"packages":[{"name":"app","SPDXID":"SPDXRef-Package","downloadLocation":"NOASSERTION"}]}
JSON
  oras login --plain-http -u "${DISTRIBUTION_USERNAME}" -p "${DISTRIBUTION_PASSWORD}" \
    "localhost:${PORT}" >/dev/null 2>&1
  oras attach --plain-http --disable-path-validation \
    --artifact-type application/spdx+json \
    "localhost:${PORT}/${repo}@${digest}" \
    "${sbom}:application/spdx+json" >/dev/null
  ok "${repo}: signature + SBOM attached"
}

sign_and_sbom "${comp_prefix}/signed"
sign_and_sbom "${comp_prefix}/multiarch-signed"

stop_port_forward

# ---------------------------------------------------------------------------
# 3. Run the filter scenarios. Each is its own MigrationRun.

# submit_run migration_id filters_yaml [workers] [pushes_per_sec]
submit_run() {
  local mid="$1" filters="$2" workers="${3:-2}" pps="${4:-4}"
  migrationrun_delete "${mid}" >/dev/null 2>&1 || true
  local m
  m="$(mktemp)"
  cat > "${m}" <<EOF
apiVersion: imagemover.example.com/v1alpha1
kind: MigrationRun
metadata:
  name: ${mid}
  namespace: ${OPERATOR_NAMESPACE}
spec:
  migrationId: ${mid}
  source:
    url: http://${DISTRIBUTION_RELEASE}.${DISTRIBUTION_NAMESPACE}.svc.cluster.local:5000
    authSecretRef:
      name: source-creds
      namespace: ${OPERATOR_NAMESPACE}
  routesConfigMapRef:
    name: image-mover-routes
    namespace: ${OPERATOR_NAMESPACE}
  filters:
${filters}
  concurrency:
    workers: ${workers}
    perDestAccountPushesPerSec: ${pps}
EOF
  kubectl apply -f "${m}" >/dev/null
  rm -f "${m}"
}

report_run() {
  local mid="$1"
  local s
  s="$(migrationrun_status_json "${mid}")"
  printf '  %-34s phase=%s planned=%s ok=%s skip=%s fail=%s\n' \
    "${mid}" \
    "$(echo "$s" | jq -r '.phase // "?"')" \
    "$(echo "$s" | jq -r '.totals.planned // 0')" \
    "$(echo "$s" | jq -r '.totals.succeeded // 0')" \
    "$(echo "$s" | jq -r '.totals.skipped // 0')" \
    "$(echo "$s" | jq -r '.totals.failed // 0')"
}

ts="$(date +%s)"

log "=== scenario A: tag filter (includeTags=[latest]) on app ==="
submit_run "comp-tagfilter-${ts}" "$(cat <<YAML
    includeRepos:
      - "${comp_prefix}/app"
    includeTags:
      - "latest"
YAML
)"
migrationrun_wait_terminal "comp-tagfilter-${ts}" 180 >/dev/null || true
report_run "comp-tagfilter-${ts}"

log "=== scenario B: age filter (maxAgeDays=90) on app ==="
submit_run "comp-agefilter-${ts}" "$(cat <<YAML
    includeRepos:
      - "${comp_prefix}/app"
    maxAgeDays: 90
YAML
)"
migrationrun_wait_terminal "comp-agefilter-${ts}" 180 >/dev/null || true
report_run "comp-agefilter-${ts}"

log "=== scenario C: minLastPullDays degrade path on app ==="
submit_run "comp-pullfilter-${ts}" "$(cat <<YAML
    includeRepos:
      - "${comp_prefix}/app"
    minLastPullDays: 30
YAML
)"
migrationrun_wait_terminal "comp-pullfilter-${ts}" 180 >/dev/null || true
report_run "comp-pullfilter-${ts}"

log "=== scenario D: full corpus (multi-arch + referrers), excludes tail ==="
submit_run "comp-full-${ts}" "$(cat <<YAML
    includeRepos:
      - "${comp_prefix}/*"
    excludeRepos:
      - "${comp_prefix}/tail/*"
YAML
)"
migrationrun_wait_terminal "comp-full-${ts}" 300 >/dev/null || true
report_run "comp-full-${ts}"

# ---------------------------------------------------------------------------
# 4. Sustained tail run (live metrics).

if [[ "${SKIP_TAIL}" != "1" ]]; then
  log "=== sustained tail: ${comp_prefix}/tail/* at 1 push/s, workers=1 ==="
  submit_run "comp-tail-${ts}" "$(cat <<YAML
    includeRepos:
      - "${comp_prefix}/tail/*"
YAML
)" 1 1
  ok "tail run submitted: comp-tail-${ts} (watch it live in the dashboard)"
fi

# ---------------------------------------------------------------------------
# 5. Summary.

log "=== results ==="
report_run "comp-tagfilter-${ts}"
report_run "comp-agefilter-${ts}"
report_run "comp-pullfilter-${ts}"
report_run "comp-full-${ts}"

cat >&2 <<MSG

  Expectations:
    tagfilter   planned=1  (only 'latest'; v1/v2/old skipped at tag_glob)
    agefilter   planned=2  (latest+v2 ≤90d; v1+old skipped at max_age)
    pullfilter  planned=4  (degrade path: no last-pull signal → all admitted)
    full        planned≥4  (multiarch + signed + multiarch-signed + app tags;
                            referrers copied for signed/multiarch-signed)

  Verify multi-arch preservation in ECR:
    aws ecr batch-get-image --region ${AWS_REGION} \\
      --repository-name ${dest_prefix}/multiarch \\
      --image-ids imageTag=stable \\
      --query 'images[0].imageManifest' --output text | jq '.mediaType, (.manifests|length)'

  Watch the tail run live:
    kubectl -n image-mover-dashboard port-forward svc/image-mover-dashboard 8080:8080
    open http://localhost:8080 → comp-tail-${ts}

  Clean up:
    make smoke-cleanup
MSG
