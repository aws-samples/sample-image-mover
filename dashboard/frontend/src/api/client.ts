/*
 * Thin fetch wrappers over the backend's JSON API. No state library
 * (no React Query, no SWR) in v1 — the API is small, the pages
 * aren't deeply hierarchical, and a hand-rolled `useFetch` plus the
 * SSE hook covers the use cases.
 */

import type {
  ConfigMapResponse,
  DashboardConfig,
  JobsResponse,
  MigrationRun,
  MigrationRunList,
  PermissionsResponse,
  PreflightResponse,
  PromQueryResponse,
  WorkersResponse,
} from "./types";

export class ApiError extends Error {
  constructor(
    public status: number,
    public route: string,
    message: string,
  ) {
    super(`${route} → ${status}: ${message}`);
  }
}

export async function getConfig(): Promise<DashboardConfig> {
  return getJSON<DashboardConfig>("/api/config");
}

export async function getPermissions(): Promise<PermissionsResponse> {
  return getJSON<PermissionsResponse>("/api/permissions");
}

async function getJSON<T>(url: string): Promise<T> {
  const res = await fetch(url, { headers: { Accept: "application/json" } });
  if (!res.ok) {
    const text = await res.text();
    throw new ApiError(res.status, url, text || res.statusText);
  }
  return (await res.json()) as T;
}

export async function listMigrationRuns(): Promise<MigrationRunList> {
  return getJSON<MigrationRunList>("/api/migrationruns");
}

export async function getMigrationRun(
  namespace: string,
  name: string,
): Promise<MigrationRun> {
  return getJSON<MigrationRun>(
    `/api/migrationruns/${encodeURIComponent(namespace)}/${encodeURIComponent(name)}`,
  );
}

export async function pauseMigrationRun(
  namespace: string,
  name: string,
  pause: boolean,
): Promise<{ pause: boolean }> {
  const url = `/api/migrationruns/${encodeURIComponent(namespace)}/${encodeURIComponent(name)}/pause`;
  const res = await fetch(url, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ pause }),
  });
  if (!res.ok) {
    const text = await res.text();
    throw new ApiError(res.status, url, text || res.statusText);
  }
  return (await res.json()) as { pause: boolean };
}

export async function getConfigMap(name: string): Promise<ConfigMapResponse> {
  return getJSON<ConfigMapResponse>(
    `/api/configmaps/${encodeURIComponent(name)}`,
  );
}

/*
 * getPreflight returns the scale-out pre-flight checks (PRD
 * docs/04-prd-scale-out.md §6.11). Each check carries a status pill
 * and a human-readable detail string; the frontend surfaces them as
 * a single tile on the runs page.
 */
export async function getPreflight(): Promise<PreflightResponse> {
  return getJSON<PreflightResponse>("/api/preflight");
}

/*
 * getJobs returns per-job state for the run, used by the RunDetail
 * heatmap. PRD docs/04-prd-scale-out.md §6.11.
 *
 * The dashboard backend proxies through to the operator's read-only
 * jobs API (internal/jobsapi); a 503 here means the backend was
 * started without --jobs-api-url, so the heatmap should render its
 * "not configured" placeholder.
 */
export async function getJobs(
  namespace: string,
  name: string,
): Promise<JobsResponse> {
  return getJSON<JobsResponse>(
    `/api/migrationruns/${encodeURIComponent(namespace)}/${encodeURIComponent(name)}/jobs`,
  );
}

/*
 * getWorkers returns the per-MigrationRun K8s Job + worker pods for
 * the run. PRD docs/04-prd-scale-out.md §6.11 worker fleet panel.
 *
 * In --execution-mode=in-pod the response carries executionMode="in-pod"
 * with job=null and pods=[]; the panel renders that as a small note
 * rather than hiding itself, so users always know what mode they're in.
 */
export async function getWorkers(
  namespace: string,
  name: string,
): Promise<WorkersResponse> {
  return getJSON<WorkersResponse>(
    `/api/migrationruns/${encodeURIComponent(namespace)}/${encodeURIComponent(name)}/workers`,
  );
}

/*
 * promQuery dispatches an instant Prometheus query through the
 * backend's /api/metrics/query proxy. Pass the PromQL as `query`;
 * the backend forwards to /api/v1/query upstream and returns the
 * raw response unchanged. A 503 here means the dashboard has no
 * Prometheus URL configured (see PRD §6.9 — Prometheus unreachable).
 */
export async function promQuery(query: string): Promise<PromQueryResponse> {
  return getJSON<PromQueryResponse>(
    `/api/metrics/query?query=${encodeURIComponent(query)}`,
  );
}

export async function promQueryRange(
  query: string,
  startUnixSec: number,
  endUnixSec: number,
  stepSec: number,
): Promise<PromQueryResponse> {
  const params = new URLSearchParams({
    query,
    start: String(startUnixSec),
    end: String(endUnixSec),
    step: String(stepSec),
  });
  return getJSON<PromQueryResponse>(`/api/metrics/query_range?${params}`);
}
