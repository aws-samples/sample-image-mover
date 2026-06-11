/*
 * Prometheus query helpers shared by the run detail and analytics
 * pages. Pure async functions over the dashboard backend's
 * /api/metrics/query[_range] proxy.
 *
 * Use the more specific helpers below; only fall back to the raw
 * `promQuery`/`promQueryRange` from `api/client` when you need the
 * full upstream JSON.
 */

import { promQuery, promQueryRange } from "@/api/client";
import type { PromInstantValue, PromRangeValue } from "@/api/types";

export interface SeriesPoint {
  /** unix seconds */
  t: number;
  v: number;
}

/*
 * rangeSeries runs a range query and collapses the result to a
 * single time series. When the underlying query is a sum-aggregate
 * Prometheus returns one series; if for some reason it returns
 * multiple (a label leaked through), we keep the first to avoid
 * silent multi-line rendering.
 */
export async function rangeSeries(
  query: string,
  startSec: number,
  endSec: number,
  stepSec: number,
): Promise<SeriesPoint[]> {
  const resp = await promQueryRange(query, startSec, endSec, stepSec);
  if (resp.status !== "success" || !resp.data) return [];
  const series = resp.data.result as PromRangeValue[];
  if (series.length === 0) return [];
  return series[0].values.map(([t, v]) => ({
    t,
    v: parseFloat(v) || 0,
  }));
}

/*
 * rangeSeriesByLabel runs a range query and returns one series per
 * value of `labelKey`. Use when the query intentionally fans out
 * (e.g. `sum by (instance) (rate(...))`) and you want to render
 * each series independently.
 *
 * Series with no label value are skipped (Prometheus returns one
 * such row when the label was dropped by the aggregator).
 */
export async function rangeSeriesByLabel(
  query: string,
  startSec: number,
  endSec: number,
  stepSec: number,
  labelKey: string,
): Promise<Map<string, SeriesPoint[]>> {
  const resp = await promQueryRange(query, startSec, endSec, stepSec);
  const out = new Map<string, SeriesPoint[]>();
  if (resp.status !== "success" || !resp.data) return out;
  for (const v of resp.data.result as PromRangeValue[]) {
    const key = v.metric[labelKey];
    if (!key) continue;
    out.set(
      key,
      v.values.map(([t, val]) => ({ t, v: parseFloat(val) || 0 })),
    );
  }
  return out;
}

/*
 * instantOneLabel runs an instant query and returns a map keyed by
 * the named label.
 */
export async function instantOneLabel(
  query: string,
  labelKey: string,
): Promise<Map<string, number>> {
  const resp = await promQuery(query);
  const out = new Map<string, number>();
  if (resp.status !== "success" || !resp.data) return out;
  for (const v of resp.data.result as PromInstantValue[]) {
    const id = v.metric[labelKey];
    const val = parseFloat(v.value[1]);
    if (id && Number.isFinite(val)) out.set(id, val);
  }
  return out;
}

/*
 * instantScalar pulls `result[0].value[1]` from an instant query.
 * Returns null when the result set is empty (vs. 0, which is a
 * meaningful answer for a `rate()` over an idle interval).
 */
export async function instantScalar(
  query: string,
): Promise<number | null> {
  const resp = await promQuery(query);
  if (resp.status !== "success" || !resp.data) return null;
  const result = resp.data.result as PromInstantValue[];
  if (result.length === 0) return null;
  const v = parseFloat(result[0].value[1]);
  return Number.isFinite(v) ? v : null;
}
