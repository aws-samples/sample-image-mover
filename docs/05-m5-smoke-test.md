# M5 — Multi-account smoke-test runbook

This document describes the staging smoke run that gates M5 → M6. The actual
run requires AWS access (three destination accounts, the source Distribution
registry, an S3 bucket, a DynamoDB table). Use this as the operator's
checklist; it's not automated.

## Goal

Drive a real end-to-end migration of ~50 repos from the staging Distribution
registry into three destination ECR accounts to confirm:

1. Pod Identity → per-account `sts:AssumeRole` → `ecr:GetAuthorizationToken`
   chain works for every destination account.
2. The DynamoDB state backend roundtrips JobResults across a deliberate pod
   restart with no duplicate copies (resumability).
3. The summary artifact lands in S3 and matches the controller's CR status
   totals.
4. Pause/resume is honored without losing progress.

## Prerequisites (one-time)

- Three destination AWS accounts; we'll call them A1/A2/A3.
- Each destination account has the IAM role `image-mover` created with a
  trust policy that allows the staging EKS cluster's operator-pod identity
  to assume it. Permissions on each role: `ecr:*` on the platform-managed
  prefix, `ecr:GetAuthorizationToken` on `*`.
- Each destination account has an ECR repository creation template
  configured for the relevant repo namespace (encryption + lifecycle settings
  per platform standards).
- A DynamoDB table `image-mover-state` in the operator's own AWS account,
  partition key `id` (string).
- An S3 bucket `platform-image-mover-summaries` in the operator's account.
- The staging Distribution registry has at least 50 repos with tagged
  manifests we're allowed to copy.

## Run procedure

1. Install the operator into the staging cluster:

   ```sh
   helm install image-mover-operator deploy/helm/image-mover-operator \
     --namespace image-mover --create-namespace \
     --set image.tag=v0.1.0 \
     --set controller.stateBackend=dynamodb \
     --set controller.stateTable=image-mover-state \
     --set controller.summaryBucket=platform-image-mover-summaries \
     --set 'serviceAccount.annotations.eks\.amazonaws\.com/role-arn=arn:aws:iam::<operator-account>:role/image-mover-operator'
   ```

2. Provision routes and source credentials:

   ```sh
   kubectl -n image-mover create secret generic source-creds \
     --from-literal=username=$DISTRIBUTION_USER \
     --from-literal=password=$DISTRIBUTION_PASS

   kubectl -n image-mover create configmap image-mover-routes \
     --from-file=routes.yaml=staging-routes.yaml
   ```

   `staging-routes.yaml` should map at least three repo prefixes to the
   three destination accounts so the per-account keychain code path is
   actually exercised.

3. Submit the run:

   ```sh
   image-mover-bulk apply -f staging-migration.yaml --watch
   ```

   `--watch` should print phase transitions every 2s. Expect the sequence
   `Pending → Planning → Running → Succeeded` (or `Failed` if regressions
   surface).

4. Mid-run, kill the operator pod once and confirm resumability:

   ```sh
   kubectl -n image-mover delete pod -l app.kubernetes.io/name=image-mover-operator
   ```

   The CR's `status.totals.succeeded` must continue advancing without
   regressing or double-counting. The DynamoDB table is the source of truth
   here; you can spot-check with `aws dynamodb scan --table-name image-mover-state | jq .Count`.

5. Mid-run (separate window), test pause:

   ```sh
   kubectl -n image-mover patch migrationrun staging-cutover --type=merge \
     -p '{"spec":{"pause": true}}'
   ```

   Phase should become `Paused`; `status.totals.inProgress` should drain to
   zero as in-flight workers complete. Then unpause:

   ```sh
   kubectl -n image-mover patch migrationrun staging-cutover --type=merge \
     -p '{"spec":{"pause": false}}'
   ```

   Phase should return to `Pending → Planning → Running` and finish without
   re-copying anything (the resumability check skips already-Succeeded jobs).

6. After terminal phase, fetch the summary artifact:

   ```sh
   kubectl -n image-mover get migrationrun staging-cutover -o jsonpath='{.status.summaryArtifactURL}'
   aws s3 cp <printed-url> -
   ```

## Acceptance criteria

- Zero failed jobs (or only failures that map to a known classification).
- `status.totals.succeeded + status.totals.skipped == status.totals.planned`.
- The summary artifact's row count matches `status.totals.planned` and
  every row has a non-empty `dest_repo`.
- ECR's per-repo digest at the destination matches the source digest for
  each migrated tag (spot-check a sample of 5 manually with `crane digest`).
- No `image_mover_throttle_total` increments for accounts under their ECR
  quota; if any throttle is observed, capture the rate so M6 can decide
  whether to lower `controller.workers`.
- Pod-restart and pause/unpause exercises both produce the same final
  state-store contents; rerunning `image-mover-bulk apply -f ... --watch`
  should be a no-op (every job HEAD-matches and skips).

If any criterion fails, capture the operator pod logs (filtered by
`migration_id`) and the corresponding rows from DynamoDB before declaring
M5 done.
