#!/usr/bin/env bash
#
# Tear down everything the smoke tests left behind.
#
# Removes:
#   - All MigrationRun CRs in the operator namespace whose name starts with smoke-.
#   - All ECR repos under the smoke prefix in this account/region.
#   - All DynamoDB rows whose src_repo starts with the smoke prefix.
#   - All S3 summary objects under image-mover/smoke-*.
#   - All source-side image tags under the smoke prefix in Distribution
#     (only attempted if the registry is reachable; skip otherwise).
#
# Idempotent: missing resources are silently skipped.

set -euo pipefail

DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=common.sh
source "${DIR}/common.sh"

require_tools kubectl aws jq

# ---------------------------------------------------------------------------
# 1. MigrationRun CRs.

# Match every test scenario's naming: run-bulk uses smoke-bulk-*,
# resumability smoke-resume-*, and the comprehensive/longrun scenarios
# use comp-* / comp-longrun-*. Anchor on those prefixes.
log "deleting MigrationRun CRs (smoke-* / comp-*)"
# Use a `while read` loop instead of `mapfile` for bash 3.2 compatibility
# (macOS ships bash 3.2 by default; mapfile arrived in bash 4).
while IFS= read -r cr; do
  [[ -z "${cr}" ]] && continue
  kubectl -n "${OPERATOR_NAMESPACE}" delete migrationrun "${cr}" --ignore-not-found=true >/dev/null
  log "  deleted ${cr}"
done < <(
  kubectl -n "${OPERATOR_NAMESPACE}" get migrationrun \
    -o jsonpath='{range .items[?(@.metadata.name)]}{.metadata.name}{"\n"}{end}' \
    2>/dev/null | grep -E '^(smoke-|comp-)' || true
)

# Per-run scaleout artifacts (--execution-mode=scaleout). The operator
# stamps every Job + worker-runconfig ConfigMap with
# app.kubernetes.io/component={worker,worker-runconfig}. The Job's
# TTLSecondsAfterFinished=3600 will GC these on its own, but smoke
# wants a clean state immediately so the next run doesn't see stale
# CMs in the watch output.
log "deleting per-run scaleout Jobs and worker-runconfig ConfigMaps"
kubectl -n "${OPERATOR_NAMESPACE}" delete job \
  -l app.kubernetes.io/component=worker \
  --ignore-not-found=true >/dev/null 2>&1 || true
kubectl -n "${OPERATOR_NAMESPACE}" delete configmap \
  -l app.kubernetes.io/component=worker-runconfig \
  --ignore-not-found=true >/dev/null 2>&1 || true

# ---------------------------------------------------------------------------
# 2. ECR repos under the smoke prefix.
#
# Repos are named per the destination template in config/samples/routes.yaml.
# For the default TEST_REPO_PREFIX=smoke the routing falls through to the
# default rule (no prefix change), so dest repos are smoke/*. The "infra/*"
# rule would prepend "platform/" — use ECR_DEST_PREFIX to override.

log "deleting ECR repos under ${ECR_DEST_PREFIX}/"
while IFS= read -r repo; do
  [[ -z "${repo}" ]] && continue
  aws ecr delete-repository \
    --region "${AWS_REGION}" \
    --repository-name "${repo}" \
    --force >/dev/null 2>&1 || true
  log "  deleted ${repo}"
done < <(
  # NB: the field is repositories[].repositoryName — there is no
  # top-level `repositoryNames`. The CLI auto-paginates, then --query
  # filters the aggregated result.
  aws ecr describe-repositories \
    --region "${AWS_REGION}" \
    --query "repositories[?starts_with(repositoryName, '${ECR_DEST_PREFIX}/')].repositoryName" \
    --output text 2>/dev/null | tr '\t' '\n' || true
)

# ---------------------------------------------------------------------------
# 3. DynamoDB state rows.
#
# We don't have a migration_id index, so we Scan + DeleteItem. Fine at
# smoke scale; not what production would do.
#
# Two kinds of rows must go, or they pile up across runs:
#   - per-job result rows, keyed by a job-ID hash, with dst_repo under
#     the destination prefix (smoke/*). These are the bulk of the rows.
#   - aggregate manifest rows, keyed by `manifest:<migration_id>`, whose
#     dst_repo is null (so the dst_repo filter misses them).
# We sweep both: `contains(dst_repo, TEST_REPO_PREFIX/)` OR
# `begins_with(id, "manifest:")`. (Earlier versions did only one or the
# other and leaked the rest.)

log "deleting DynamoDB rows (dst_repo ${TEST_REPO_PREFIX}/* or id manifest:*)"
ids="$(aws dynamodb scan \
  --region "${AWS_REGION}" \
  --table-name "${STATE_TABLE}" \
  --filter-expression 'contains(dst_repo, :p) OR begins_with(id, :m)' \
  --expression-attribute-values "{\":p\": {\"S\": \"${TEST_REPO_PREFIX}/\"}, \":m\": {\"S\": \"manifest:\"}}" \
  --query 'Items[].id.S' \
  --output text 2>/dev/null | tr '\t' '\n' || true)"
for id in ${ids}; do
  [[ -z "${id}" ]] && continue
  aws dynamodb delete-item \
    --region "${AWS_REGION}" \
    --table-name "${STATE_TABLE}" \
    --key "{\"id\": {\"S\": \"${id}\"}}" >/dev/null 2>&1 || true
done
log "  removed $(echo "${ids}" | wc -w | tr -d ' ') row(s)"

# ---------------------------------------------------------------------------
# 4. S3 summary artifacts.

log "deleting S3 summary artifacts under s3://${SUMMARY_BUCKET}/image-mover/smoke-*"
aws s3 rm "s3://${SUMMARY_BUCKET}/image-mover/" \
  --recursive \
  --exclude '*' \
  --include 'smoke-*' >/dev/null 2>&1 || true

# ---------------------------------------------------------------------------
# 5. Source registry — OPT-IN only. By default we LEAVE the seeded source
# images in Distribution so repeated runs don't have to re-seed (seeding
# is the slowest step). Cleanup's job is to tear down the destination
# (ECR), state (DynamoDB), CRs, and S3 summaries — not the test corpus.
# Set WIPE_SOURCE=1 to also delete the source-side smoke images.
: "${WIPE_SOURCE:=0}"

if [[ "${WIPE_SOURCE}" != "1" ]]; then
  log "leaving source registry images intact (set WIPE_SOURCE=1 to delete them)"
elif kubectl -n "${DISTRIBUTION_NAMESPACE}" get svc "${DISTRIBUTION_RELEASE}" >/dev/null 2>&1; then
  log "wiping source-side test images under ${TEST_REPO_PREFIX}/"
  # start_port_forward calls `fail` (which `exit 1`s) on any failure.
  # Run the whole port-forward + delete sequence in a subshell so a
  # transient port-forward problem doesn't abort cleanup — wiping the
  # in-cluster registry is the lowest-priority step (it just keeps
  # repos tidy across runs); cleanup must still claim success so the
  # downstream smoke run can proceed.
  #
  # On exit we tee a status code: 0 = wiped, 1 = port-forward failed,
  # 2 = registry rejected DELETE (storage.delete.enabled not set on the
  # chart). The 2 case is the silent footgun we hit historically — the
  # script reported "wiped" while every DELETE returned UNSUPPORTED.
  pf_rc=0
  pf_out="$(mktemp -t image-mover-cleanup-pf.XXXXXX)"
  (
    set +e
    start_port_forward 2>/dev/null || exit 1
    crane_login
    delete_failed=0
    while IFS= read -r repo; do
      [[ -z "${repo}" ]] && continue
      while IFS= read -r tag; do
        [[ -z "${tag}" ]] && continue
        if ! crane delete --insecure \
            "localhost:${DISTRIBUTION_PORT_FORWARD}/${repo}:${tag}" \
            >/dev/null 2>>"${pf_out}"; then
          delete_failed=1
        fi
      done < <(crane ls --insecure "localhost:${DISTRIBUTION_PORT_FORWARD}/${repo}" 2>/dev/null || true)
    done < <(crane catalog --insecure "localhost:${DISTRIBUTION_PORT_FORWARD}" 2>/dev/null \
              | grep "^${TEST_REPO_PREFIX}/" || true)
    stop_port_forward
    exit "${delete_failed}"  # 0 = all deletes succeeded, 1 = at least one rejected
  ) || pf_rc=$?
  # The subshell exits 1 in two distinct ways: (a) start_port_forward
  # failed before deletes ran, (b) at least one delete returned non-zero.
  # We re-classify (b) as 2 by checking for the captured error text so
  # the user gets a different remediation message.
  if [[ "${pf_rc}" -eq 1 ]] && grep -q 'UNSUPPORTED\|DELETE' "${pf_out}" 2>/dev/null; then
    pf_rc=2
  fi
  case "${pf_rc}" in
    0)
      log "  source registry wiped"
      ;;
    1)
      warn "could not reach Distribution to wipe source images; skipping"
      ;;
    2)
      warn "registry rejected DELETE (storage.delete.enabled is off in the helm chart)"
      warn "  set storage.delete.enabled=true and 'helm upgrade distribution' to fix"
      [[ -s "${pf_out}" ]] && warn "  first error: $(head -1 "${pf_out}")"
      ;;
    *)
      warn "source-registry wipe exited with rc=${pf_rc}; check ${pf_out}"
      ;;
  esac
  rm -f "${pf_out}"

  # ---------------------------------------------------------------------
  # 6. Drop the per-repo S3 prefixes so the catalog stops listing empties.
  #
  # crane delete only removes the manifest reference; the repository
  # directory under docker/registry/v2/repositories/<repo>/ stays behind,
  # which is what _catalog enumerates. The official answer is `registry
  # garbage-collect`, but that scans every blob in the bucket and can
  # take many minutes at any non-trivial repo count — the script just
  # appeared to hang.
  #
  # Targeted prefix delete is faster and good enough for smoke: we know
  # the prefix shape (TEST_REPO_PREFIX/) and only those repos. Layer
  # blobs under docker/registry/v2/blobs/ remain — they're content-
  # addressed and cheap, and a real GC pass can sweep them later if
  # storage matters.
  #
  # Looks up the bucket from the running registry deployment so we don't
  # have to thread it through env. Falls back to a warn if it isn't set
  # (chart misconfigured) rather than guessing.
  if [[ "${pf_rc}" -eq 0 ]]; then
    log "removing S3 catalog entries under ${TEST_REPO_PREFIX}/"
    bucket="$(kubectl -n "${DISTRIBUTION_NAMESPACE}" get deploy \
      "${DISTRIBUTION_RELEASE}" \
      -o jsonpath='{range .spec.template.spec.containers[0].env[?(@.name=="REGISTRY_STORAGE_S3_BUCKET")]}{.value}{end}' \
      2>/dev/null || true)"
    if [[ -n "${bucket}" ]]; then
      if aws s3 rm \
          "s3://${bucket}/docker/registry/v2/repositories/${TEST_REPO_PREFIX}/" \
          --recursive \
          --region "${AWS_REGION}" \
          --only-show-errors >/dev/null 2>&1; then
        log "  catalog entries removed (blobs left for the next real GC pass)"
      else
        warn "S3 prefix delete failed; catalog may still list ${TEST_REPO_PREFIX}/* repos"
      fi
    else
      warn "could not resolve S3 bucket from registry deployment; skipping catalog cleanup"
    fi
  fi
fi

ok "cleanup done"
