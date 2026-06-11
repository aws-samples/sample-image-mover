/*
 * TypeScript shapes mirroring the relevant subset of the
 * MigrationRun CRD (`api/v1alpha1/migrationrun_types.go`). Hand-
 * maintained for v1; codegen from the K8s OpenAPI is a v2 nicety.
 *
 * Only fields the dashboard actually displays are included. Adding
 * a field here without a corresponding UI is fine — TypeScript will
 * just keep us honest when we later wire it in.
 */

export type MigrationRunPhase =
  | ""
  | "Pending"
  | "Planning"
  | "Running"
  | "Succeeded"
  | "Failed"
  | "Paused";

/*
 * isTerminalPhase reports whether a run has reached a final state and
 * will produce no further metrics. Run-detail panels use this to stop
 * polling Prometheus once the run is done — a finished run's counters
 * are frozen (and, for scaleout, the worker pods have exited and the
 * pushgateway just holds the final values), so re-querying every 60s
 * only adds load and risks the rate-decay artifact making a completed
 * run look idle. Paused is NOT terminal: a paused run can resume.
 */
export function isTerminalPhase(phase: MigrationRunPhase | undefined): boolean {
  return phase === "Succeeded" || phase === "Failed";
}

export interface ObjectMeta {
  name: string;
  namespace: string;
  creationTimestamp?: string;
  generation?: number;
  resourceVersion?: string;
}

export interface SecretRef {
  name: string;
  namespace: string;
}

export interface ConfigMapRef {
  name: string;
  namespace: string;
}

export interface MigrationRunSpec {
  migrationId: string;
  source: { url: string; authSecretRef: SecretRef };
  routesConfigMapRef: ConfigMapRef;
  filters?: {
    includeRepos?: string[];
    excludeRepos?: string[];
    includeTags?: string[];
    excludeTags?: string[];
    maxAgeDays?: number;
    minLastPullDays?: number;
  };
  concurrency?: {
    workers?: number;
    perDestAccountPushesPerSec?: number;
    perSourcePullsPerSec?: number;
  };
  retries?: {
    maxAttempts?: number;
    backoff?: "exponential" | "constant";
    initialDelay?: string;
    maxDelay?: string;
  };
  dryRun?: boolean;
  disableReferrers?: boolean;
  includeReferrerTags?: boolean;
  pause?: boolean;
}

export interface MigrationRunTotals {
  planned?: number;
  succeeded?: number;
  skipped?: number;
  failed?: number;
  inProgress?: number;
}

export interface Condition {
  type: string;
  status: "True" | "False" | "Unknown";
  reason?: string;
  message?: string;
  lastTransitionTime?: string;
}

export interface MigrationRunStatus {
  phase?: MigrationRunPhase;
  startedAt?: string;
  completedAt?: string;
  totals?: MigrationRunTotals;
  summaryArtifactURL?: string;
  observedGeneration?: number;
  conditions?: Condition[];
}

export interface MigrationRun {
  apiVersion?: string;
  kind?: string;
  metadata: ObjectMeta;
  spec: MigrationRunSpec;
  status?: MigrationRunStatus;
}

export interface MigrationRunList {
  apiVersion?: string;
  kind?: string;
  metadata?: { resourceVersion?: string };
  items: MigrationRun[];
}

/*
 * SSE payload from /api/stream. Backend emits one of these per
 * detected change; the frontend uses it to invalidate cached lists
 * or update phase pills inline.
 */
export interface WatchEvent {
  type: "added" | "modified" | "deleted";
  namespace: string;
  name: string;
  phase?: MigrationRunPhase;
}

export interface ConfigMapResponse {
  name: string;
  namespace: string;
  data: Record<string, string>;
}

export interface DashboardConfig {
  summaryRegion: string;
  prometheusConfigured: boolean;
  /** True when --jobs-api-url is wired so the heatmap can fetch
   * per-job state from the operator. */
  jobsAPIConfigured: boolean;
  /** Backend binary version, "dev" for un-stamped builds. */
  version: string;
}

export interface PermissionCheck {
  verb: string;
  group?: string;
  resource: string;
  namespace?: string;
  allowed: boolean;
  reason?: string;
}

export interface PermissionsResponse {
  checks: PermissionCheck[];
}

/*
 * Prometheus instant query response. We pass the upstream JSON
 * through unchanged, so this is the standard prom-http-api shape.
 */
export interface PromInstantValue {
  metric: Record<string, string>;
  value: [number, string]; // [unix-seconds, value-as-string]
}

export interface PromRangeValue {
  metric: Record<string, string>;
  values: Array<[number, string]>;
}

export interface PromQueryResponse {
  status: "success" | "error";
  errorType?: string;
  error?: string;
  data?: {
    resultType: "vector" | "matrix" | "scalar" | "string";
    result: PromInstantValue[] | PromRangeValue[];
  };
}

// WorkersResponse mirrors the Go workersResponse on the backend.
// PRD docs/04-prd-scale-out.md §6.11 (worker fleet panel).
export interface WorkerJob {
  name: string;
  parallelism: number;
  completions: number;
  active: number;
  succeeded: number;
  failed: number;
  startTime?: string;
  conditions?: string[];
}

export interface WorkerPod {
  name: string;
  node?: string;
  phase: string;
  startTime?: string;
}

export interface WorkersResponse {
  // "scaleout"           — operator created a worker Job; pods exist
  //                        (or did, before TTL cleanup)
  // "scaleout-skipped"   — operator short-circuited because every
  //                        planned job was already terminal in DDB,
  //                        so it never created the K8s Job
  // "in-pod"             — pre-scaleout-rollout run, OR operator is
  //                        running with --execution-mode=in-pod
  executionMode: "in-pod" | "scaleout" | "scaleout-skipped";
  job: WorkerJob | null;
  pods: WorkerPod[];
}

// Pre-flight check status (PRD docs/04-prd-scale-out.md §6.11).
// "skipped" means the check was disabled/unavailable, not that it
// passed.
export type PreflightStatus = "ok" | "warn" | "fail" | "skipped";

export interface PreflightCheck {
  name: string;
  title: string;
  status: PreflightStatus;
  detail: string;
}

export interface PreflightResponse {
  checks: PreflightCheck[];
}

// JobsResponse mirrors the operator's internal/jobsapi response.
// PRD docs/04-prd-scale-out.md §6.11 (live job-state heatmap).
export type JobStatus =
  | "Pending"
  | "InProgress"
  | "Succeeded"
  | "Skipped"
  | "Failed";

export interface JobCounts {
  planned: number;
  pending: number;
  inProgress: number;
  succeeded: number;
  skipped: number;
  failed: number;
}

export interface JobRow {
  id: string;
  source: string;
  dest: string;
  destAccount?: string;
  status: JobStatus;
  attemptNum?: number;
  error?: string;
}

export interface JobsResponse {
  migrationId: string;
  counts: JobCounts;
  jobs: JobRow[];
}
