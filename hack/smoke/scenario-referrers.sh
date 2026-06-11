#!/usr/bin/env bash
#
# Scenario: referrer discovery + copy (cosign signature + OCI 1.1 SBOM).
#
# 1. Seed one image into Distribution.
# 2. Sign it with cosign (ephemeral keypair, --tlog-upload=false).
# 3. Attach a tiny SPDX SBOM via `oras attach` (the modern OCI 1.1 path,
#    matching what syft/trivy/Wolfi-style tooling uses in production).
# 4. Verify both referrers exist at the source.
# 5. Run the migration.
# 6. Verify the JobResult records referrers_found >= 2, referrers_copied
#    matches, and the destination ECR repo holds parent + 2 referrers.
#
# Cosign + oras are required:
#   brew install cosign oras
# Keypair is generated in a tempdir per run; nothing is reused.

set -euo pipefail

DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=common.sh
source "${DIR}/common.sh"

require_tools kubectl crane curl lsof aws jq cosign oras
require_kubectl_context
require_aws_creds

scenario_name="referrers"
start_ts="$(now)"
result="PASS"
notes=""

migration_id="smoke-referrers-$(date +%s)"
src_repo="${TEST_REPO_PREFIX}/signed"
src_tag="v1"

start_port_forward
crane_login

# ---------------------------------------------------------------------------
# Seed the parent image (a tiny synthetic).

crane_push_synthetic "${src_repo}" "${src_tag}" 4096

# Resolve the parent's digest — we need it for both `cosign sign` and the
# operator's referrer discovery (which works by digest, not tag).
parent_digest="$(crane digest --insecure \
  "localhost:${DISTRIBUTION_PORT_FORWARD}/${src_repo}:${src_tag}")"
log "parent digest: ${parent_digest}"

# ---------------------------------------------------------------------------
# Sign with cosign.

cosign_dir="$(mktemp -d)"
trap 'rm -rf "${cosign_dir}"; stop_port_forward' EXIT

# cosign generate-key-pair prompts for a password unless COSIGN_PASSWORD is set.
export COSIGN_PASSWORD="smoke-test"

(cd "${cosign_dir}" && cosign generate-key-pair >/dev/null 2>&1)
log "ephemeral cosign keypair generated"

# Cosign 2.x flips on --use-signing-config by default, which forces a Rekor
# upload. Disable both the signing-config path and tlog-upload so we only
# push the .sig artifact to the registry.
# --allow-insecure-registry lets cosign hit our plain-HTTP port-forward.
cosign sign \
  --key "${cosign_dir}/cosign.key" \
  --use-signing-config=false \
  --tlog-upload=false \
  --allow-insecure-registry \
  --yes \
  "localhost:${DISTRIBUTION_PORT_FORWARD}/${src_repo}@${parent_digest}" >/dev/null

ok "signature pushed"

# ---------------------------------------------------------------------------
# Attach an SBOM with oras.
#
# oras attach pushes an arbitrary OCI 1.1 referrer with a chosen artifactType.
# We use `application/spdx+json` (one of the canonical SPDX media types) so
# the metrics ReferrerKind() helper labels it as "sbom" rather than "other".

sbom_file="${cosign_dir}/sbom.spdx.json"
cat > "${sbom_file}" <<'JSON'
{
  "spdxVersion": "SPDX-2.3",
  "dataLicense": "CC0-1.0",
  "SPDXID": "SPDXRef-DOCUMENT",
  "name": "smoke-test-sbom",
  "documentNamespace": "https://example.com/smoke-test",
  "creationInfo": { "created": "2026-01-01T00:00:00Z", "creators": ["Tool: image-mover-smoke"] },
  "packages": [
    { "name": "synthetic", "SPDXID": "SPDXRef-Package", "downloadLocation": "NOASSERTION" }
  ]
}
JSON

# --plain-http (not --insecure): Distribution behind a port-forward speaks
# plain HTTP, not HTTPS-with-bad-cert. `--insecure` would mean "skip TLS
# verification" which fails on a non-TLS server.
oras login \
  --plain-http \
  --username "${DISTRIBUTION_USERNAME}" \
  --password "${DISTRIBUTION_PASSWORD}" \
  "localhost:${DISTRIBUTION_PORT_FORWARD}" >/dev/null 2>&1

# `oras attach --plain-http` is needed because Distribution is on http://.
# `--artifact-type` sets the OCI 1.1 referrer's artifactType, which the
# operator's discoverer + metrics use to classify the artifact.
# `--disable-path-validation` is required by oras 1.3+ when the file path
# is absolute (we use mktemp -d so it always is).
oras attach \
  --plain-http \
  --disable-path-validation \
  --artifact-type application/spdx+json \
  "localhost:${DISTRIBUTION_PORT_FORWARD}/${src_repo}@${parent_digest}" \
  "${sbom_file}:application/spdx+json" >/dev/null

ok "SBOM attached via oras"

# ---------------------------------------------------------------------------
# Confirm at least one referrer artifact exists at the source.
#
# After both cosign sign and oras attach, the source registry holds:
#   - cosign signature: under sha256-<hex> (OCI 1.1 fallback tag) on cosign 2.x,
#     or sha256-<hex>.sig on legacy cosign.
#   - SBOM: discoverable via the OCI Referrers API (oras populates it directly)
#     and/or the fallback tag.
fallback_tag="$(echo "${parent_digest}" | sed 's/:/-/')"
legacy_sig_tag="${fallback_tag}.sig"

fallback_digest="$(crane digest --insecure \
  "localhost:${DISTRIBUTION_PORT_FORWARD}/${src_repo}:${fallback_tag}" 2>/dev/null || echo "")"
legacy_digest="$(crane digest --insecure \
  "localhost:${DISTRIBUTION_PORT_FORWARD}/${src_repo}:${legacy_sig_tag}" 2>/dev/null || echo "")"

if [[ -n "${fallback_digest}" ]]; then
  log "fallback-tag discoverable: ${fallback_tag} → ${fallback_digest}"
fi
if [[ -n "${legacy_digest}" ]]; then
  log "legacy cosign tag discoverable: ${legacy_sig_tag} → ${legacy_digest}"
fi

# Sanity-check the Referrers API directly so we know oras's SBOM landed.
referrers_count="$(curl -sf -u "${DISTRIBUTION_USERNAME}:${DISTRIBUTION_PASSWORD}" \
  "http://localhost:${DISTRIBUTION_PORT_FORWARD}/v2/${src_repo}/referrers/${parent_digest}" \
  2>/dev/null \
  | jq -r '.manifests | length' 2>/dev/null || echo 0)"
log "Referrers API returns ${referrers_count} entries"

if [[ -z "${fallback_digest}" && -z "${legacy_digest}" && "${referrers_count}" == "0" ]]; then
  fail "no referrer artifact discoverable via fallback tag, legacy tag, or Referrers API"
fi

# Stop the port-forward — the operator talks to the in-cluster Service URL,
# not localhost. Leaving it running just wastes a port.
stop_port_forward

# ---------------------------------------------------------------------------
# Run the migration. We narrow the filter so we ONLY pick up smoke/signed,
# keeping the assertion focused on the one job we care about.

migrationrun_delete "${migration_id}"

manifest="$(mktemp)"
trap 'rm -f "${manifest}"; rm -rf "${cosign_dir}"' EXIT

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
      - "${src_repo}"
    # Note: cosign and oras both push referrer manifests as side-channel
    # tags in the same repo (sha256-<hex> for the OCI 1.1 fallback index,
    # plus the legacy .sig/.sbom/.att variants). The operator's planner
    # skips those tags by default — see spec.includeReferrerTags. We rely
    # on that default behavior here.
  concurrency:
    workers: 1
EOF

migrationrun_apply "${manifest}"
log "waiting for ${migration_id} to reach terminal phase"
phase="$(migrationrun_wait_terminal "${migration_id}" 300 || true)"
status_json="$(migrationrun_status_json "${migration_id}")"
planned="$(echo "${status_json}" | jq -r '.totals.planned // 0')"
succeeded="$(echo "${status_json}" | jq -r '.totals.succeeded // 0')"

# ---------------------------------------------------------------------------
# Verification.

if [[ "${phase}" != "Succeeded" || "${succeeded}" != "1" ]]; then
  warn "expected Succeeded/1, got phase=${phase} succeeded=${succeeded}"
  result="FAIL"
fi

# Pull the summary JSON from S3 and check the JobResult's referrer counters.
summary="$(s3_summary_get "${migration_id}" || true)"
if [[ -z "${summary}" ]]; then
  warn "summary artifact unavailable"
  result="FAIL"
else
  refs_found="$(echo "${summary}" | jq -r '.jobs[0].referrers_found // 0')"
  refs_copied="$(echo "${summary}" | jq -r '.jobs[0].referrers_copied // 0')"
  refs_failed="$(echo "${summary}" | jq -r '.jobs[0].referrers_failed // 0')"

  # We pushed two referrers (cosign signature + oras SBOM). Modern cosign
  # stores the signature under the OCI 1.1 fallback tag, and oras attach
  # writes via the Referrers API — both should be discoverable.
  if (( refs_found < 2 )); then
    warn "referrers_found=${refs_found}, expected >=2 (cosign sig + SBOM)"
    result="FAIL"
  fi
  if (( refs_copied != refs_found )); then
    warn "referrers_copied=${refs_copied} != referrers_found=${refs_found}"
    result="FAIL"
  fi
  if (( refs_failed > 0 )); then
    warn "referrers_failed=${refs_failed}"
    result="FAIL"
  fi
  notes="planned=${planned} ok=${succeeded} refs_found=${refs_found} refs_copied=${refs_copied}"
fi

# Verify the parent + 2 referrers landed at the destination. The operator
# pushes referrers into the same dest repo as the parent (per
# pkg/mover/copy/CopyReferrer), so we should see at least 3 distinct manifests.
dest_repo="${ECR_DEST_PREFIX}/signed"
if ecr_repo_exists "${dest_repo}"; then
  count="$(ecr_image_count "${dest_repo}")"
  if (( count >= 3 )); then
    ok "destination repo ${dest_repo} contains ${count} artifacts (parent + signature + SBOM)"
  else
    warn "destination repo ${dest_repo} has ${count} artifacts; expected >=3"
    result="FAIL"
  fi
else
  warn "destination repo ${dest_repo} not found"
  result="FAIL"
fi

duration="$(elapsed "${start_ts}")"

if [[ "${result}" == "PASS" ]]; then
  ok "${scenario_name}: ${notes}"
else
  warn "${scenario_name}: ${notes}"
fi

if [[ -f "${SMOKE_REPORT}" ]]; then
  report_row "${scenario_name}" "${result}" "${duration}" "${notes}"
fi

[[ "${result}" == "PASS" ]] || exit 1
