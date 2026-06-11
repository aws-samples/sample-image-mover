import { memo, useEffect, useState } from "react";
import { isPrometheusUnreachable } from "@/api/hooks";
import type { MigrationRunList } from "@/api/types";
import { formatPercent } from "@/lib/format";
import { splitRate } from "@/lib/split";
import { instantScalar, rangeSeries, type SeriesPoint } from "@/lib/prom";
import { Sparkline } from "./charts/Sparkline";
import type { WindowChoice } from "./TimeWindow";

/*
 * AnalyticsKpiStrip — four KPI cards at the top of the analytics
 * page (PRD §6.4). Each card is a glass-panel with a value + a
 * tiny sparkline driven by the same window selector that drives
 * the charts below.
 *
 * Card values (queries are operator-wide; per-run scoping is v2):
 *   Total Throughput → sum(rate(image_mover_jobs_total[1m]))
 *   Error Rate       → sum(rate(jobs_total{status="Failed"})) / sum(rate(jobs_total))
 *   p95 Latency      → histogram_quantile(0.95, ...)   in seconds, not ms
 *   Active Runs      → count of CRs in non-terminal phase  (K8s API, no spark)
 *
 * The mock had "Active Workers 842/1000" — replaced with
 * "Active MigrationRuns" per PRD §6.4 NG4.
 */

interface Props {
  window: WindowChoice;
  runs: MigrationRunList | null;
}

interface KpiData {
  throughputNow: number | null;
  errorRateNow: number | null;
  p95Now: number | null;
  throughputSpark: SeriesPoint[];
  errorRateSpark: SeriesPoint[];
  p95Spark: SeriesPoint[];
  unavailable: boolean;
}

export function AnalyticsKpiStrip({ window: w, runs }: Props) {
  const [data, setData] = useState<KpiData>(emptyKpi());
  const activeRuns = countActive(runs);

  useEffect(() => {
    let cancelled = false;
    const tick = async () => {
      const end = Math.floor(Date.now() / 1000);
      const start = end - w.windowSec;
      try {
        // `or vector(0)` is critical — when the operator has seen no
        // jobs in the window the rate() expression returns an empty
        // result, which our scalar parser turns into null and the
        // KPI card renders "—". For these cards "0" is the right
        // answer in the no-activity case (and the user reads it as
        // "the system is idle", not "the metric is broken").
        //
        // The error-rate query uses increase()/increase() so the
        // ratio is honest at any throughput — rate()/rate() with
        // clamp_min(denom, 1) was silently returning the wrong
        // percentage whenever rate < 1.
        const [tNow, eNow, pNow, tSpark, eSpark, pSpark] = await Promise.all([
          // 2m window — see KpiStrip.tsx for rationale (Prometheus
          // needs ≥2 samples to compute rate, and most chart
          // installs scrape at 1m intervals so a 1m window often
          // catches only one sample).
          instantScalar(`sum(rate(image_mover_jobs_total[2m])) or vector(0)`),
          instantScalar(
            `(sum(increase(image_mover_jobs_total{status="Failed"}[5m]))` +
              ` / sum(increase(image_mover_jobs_total[5m])))` +
              ` or vector(0)`,
          ),
          instantScalar(
            `histogram_quantile(0.95, sum by (le) (rate(image_mover_job_duration_seconds_bucket[5m])))` +
              ` or vector(0)`,
          ),
          rangeSeries(
            `sum(rate(image_mover_jobs_total[2m])) or vector(0)`,
            start,
            end,
            w.stepSec,
          ),
          rangeSeries(
            `(sum(increase(image_mover_jobs_total{status="Failed"}[5m]))` +
              ` / sum(increase(image_mover_jobs_total[5m])))` +
              ` or vector(0)`,
            start,
            end,
            w.stepSec,
          ),
          rangeSeries(
            `histogram_quantile(0.95, sum by (le) (rate(image_mover_job_duration_seconds_bucket[5m])))` +
              ` or vector(0)`,
            start,
            end,
            w.stepSec,
          ),
        ]);
        if (cancelled) return;
        setData({
          throughputNow: tNow,
          errorRateNow: eNow,
          p95Now: pNow,
          throughputSpark: tSpark,
          errorRateSpark: eSpark,
          p95Spark: pSpark,
          unavailable: false,
        });
      } catch (e) {
        if (cancelled) return;
        if (e instanceof Error && isPrometheusUnreachable(e)) {
          setData({ ...emptyKpi(), unavailable: true });
        }
      }
    };
    tick();
    const id = window.setInterval(tick, w.refreshIntervalMs);
    return () => {
      cancelled = true;
      window.clearInterval(id);
    };
  }, [w]);

  const throughputVU = splitRate(data.throughputNow);

  return (
    <section className="grid grid-cols-1 md:grid-cols-2 lg:grid-cols-4 gap-3">
      <KpiCard
        label="Total Throughput"
        value={throughputVU.value}
        unit={throughputVU.unit}
        accent="primary"
        unavailable={data.unavailable}
        tooltip="Operator-wide rate of jobs reaching a terminal state over the last 2 minutes. The window is 2m (not 1m) because Prometheus needs ≥ 2 samples in the window to compute a rate, and most chart installs scrape at 1m intervals."
      >
        <Sparkline points={data.throughputSpark} color="#8ed5ff" />
      </KpiCard>

      <KpiCard
        label="Error Rate"
        value={formatPercent(data.errorRateNow, 2)}
        unit=""
        accent="error"
        unavailable={data.unavailable}
        tooltip="Fraction of jobs that failed over the last 5 minutes. clamp_min on the denominator avoids divide-by-zero before any work has happened."
      >
        <Sparkline points={data.errorRateSpark} color="#ffb4ab" />
      </KpiCard>

      <KpiCard
        // PRD §6.4: unit is seconds, not ms.
        label="p95 Latency"
        value={formatSeconds(data.p95Now)}
        unit="s"
        accent="primary"
        unavailable={data.unavailable}
        tooltip="95th-percentile per-job copy duration in seconds. Histogram derived from image_mover_job_duration_seconds_bucket. Skipped jobs (resumability) aren't included."
      >
        <Sparkline points={data.p95Spark} color="#8ed5ff" />
      </KpiCard>

      <KpiCard
        label="Active MigrationRuns"
        value={String(activeRuns)}
        unit=""
        accent="tertiary"
        tooltip="Count of MigrationRun CRs currently in a non-terminal phase. K8s API."
      >
        <span className="material-symbols-outlined text-tertiary/40 text-[32px]">
          rocket_launch
        </span>
      </KpiCard>
    </section>
  );
}

interface KpiCardProps {
  label: string;
  value: string;
  unit: string;
  accent: "primary" | "tertiary" | "error";
  unavailable?: boolean;
  tooltip?: string;
  children: React.ReactNode;
}

const KpiCard = memo(KpiCardImpl);

function KpiCardImpl({
  label,
  value,
  unit,
  accent,
  unavailable,
  tooltip,
  children,
}: KpiCardProps) {
  const valueClass =
    accent === "error"
      ? "text-error"
      : accent === "tertiary"
        ? "text-tertiary"
        : "text-primary";
  return (
    <div className="glass-panel p-4 rounded-xl flex flex-col justify-between gap-3">
      <div className="flex items-center gap-1">
        <span className="font-label-caps text-label-caps text-on-surface-variant uppercase tracking-widest">
          {label}
        </span>
        {tooltip && (
          <span
            className="material-symbols-outlined text-[12px] text-on-surface-variant/60 cursor-help"
            title={tooltip}
          >
            info
          </span>
        )}
      </div>
      <div className="flex items-end justify-between gap-2">
        <div className="flex items-baseline gap-1.5">
          <span
            className={`font-headline-lg text-headline-lg font-code-md ${valueClass}`}
            title={unavailable ? "Prometheus is not configured" : undefined}
          >
            {unavailable ? "—" : value}
          </span>
          {unit && (
            <span className="font-label-caps text-label-caps text-on-surface-variant uppercase tracking-widest">
              {unit}
            </span>
          )}
        </div>
        <div className="flex items-end">{children}</div>
      </div>
    </div>
  );
}

function emptyKpi(): KpiData {
  return {
    throughputNow: null,
    errorRateNow: null,
    p95Now: null,
    throughputSpark: [],
    errorRateSpark: [],
    p95Spark: [],
    unavailable: false,
  };
}

function countActive(runs: MigrationRunList | null): number {
  if (!runs) return 0;
  return runs.items.filter((mr) => {
    const p = mr.status?.phase;
    return p === "Pending" || p === "Planning" || p === "Running" || p === "Paused";
  }).length;
}

/*
 * formatSeconds reuses the bytes-style precision rules so the KPI
 * tile renders "0.42 s", "8.5 s", "142 s" without crowding.
 */
function formatSeconds(s: number | null): string {
  if (s == null || !Number.isFinite(s)) return "—";
  if (s === 0) return "0";
  if (s < 1) return s.toFixed(2);
  if (s < 100) return s.toFixed(1);
  return Math.round(s).toLocaleString();
}

