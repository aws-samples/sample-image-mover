import { memo, useEffect, useState } from "react";
import { promQuery } from "@/api/client";
import { isPrometheusUnreachable } from "@/api/hooks";
import type { MigrationRunList, PromInstantValue } from "@/api/types";
import { formatCount, formatPercent } from "@/lib/format";
import { splitBytes, splitRate } from "@/lib/split";

interface Props {
  runs: MigrationRunList | null;
}

/*
 * KpiStrip — the Bento card row at the top of the runs list.
 *
 * Four tiles, each PRD §6.2:
 *
 *   Active Runs         — count of CRs in non-terminal phase (K8s API)
 *   Global Throughput   — sum(rate(image_mover_jobs_total[1m])) (Prom)
 *   Success Rate (24h)  — succeeded / all (Prom)
 *   Total Migrated      — sum(image_mover_bytes_copied_total) (Prom)
 *
 * Prometheus tiles re-poll every 15s (PRD §6.5). When Prometheus is
 * unreachable the three Prom tiles render "—" and no error banner —
 * the page-level RunsList component owns the persistent banner; here
 * we just degrade quietly.
 */
export function KpiStrip({ runs }: Props) {
  const activeRuns = countActive(runs);
  // Window is 2m, not 1m, because Prometheus needs ≥ 2 samples in
  // the window to compute a rate. Many clusters scrape at 1m
  // intervals (the chart we ship has scrape_interval: 1m), so a 1m
  // window often catches a single sample and returns empty —
  // making the card stick at 0 even when work is happening. 2m
  // guarantees two samples at any reasonable scrape interval.
  const throughput = usePromScalar(
    `sum(rate(image_mover_jobs_total[2m])) or vector(0)`,
  );
  // Success rate is computed from MigrationRun CR .status.totals, NOT
  // from Prometheus. This is deliberate: controller-side run failures
  // (a failed scaleout setup — PutManifest/ConfigMap/Job create errors)
  // mark the CR phase Failed and set totals.failed, but they never call
  // RecordJob, so no image_mover_jobs_total{status="Failed"} series is
  // ever emitted. A Prometheus-based rate therefore reads 100% even
  // when runs failed. DynamoDB shares the same blind spot. The CR
  // status is the only failure-complete source — and the runs list is
  // already in hand here, so this costs no extra query and survives
  // Prometheus being down.
  const successRate = successRateFromRuns(runs);
  const totalBytes = usePromScalar(
    `sum(image_mover_bytes_copied_total) or vector(0)`,
  );

  const throughputVU = splitRate(throughput.value);
  const totalVU = splitBytes(totalBytes.value);

  return (
    <section className="grid grid-cols-1 md:grid-cols-4 gap-3 mb-8">
      <KpiCard
        label="Active Runs"
        value={formatCount(activeRuns)}
        icon="sync"
        tooltip="Count of MigrationRun CRs currently in a non-terminal phase (Pending, Planning, Running, or Paused). K8s API."
      />
      <KpiCard
        label="Global Throughput (2m)"
        value={throughputVU.value}
        unit={throughputVU.unit}
        icon="speed"
        unavailable={throughput.unavailable}
        tooltip="Operator-wide rate of jobs reaching a terminal state over the last 2 minutes. Decays to 0 within ~2 minutes of any run completing — '0 jobs/sec' here means no work in that window, not that the engine is broken. PromQL: sum(rate(image_mover_jobs_total[2m]))."
      />
      <KpiCard
        label="Success Rate (24h)"
        value={formatPercent(successRate.value)}
        icon="trending_up"
        accent="secondary"
        unavailable={successRate.unavailable}
        tooltip="Fraction of jobs that succeeded across MigrationRuns started in the last 24 hours. Skipped jobs (resumability hits) count as success. Computed from each run's status.totals (K8s API), not Prometheus — so runs that failed during setup (before any worker ran) are still counted as failures."
      />
      <KpiCard
        label="Total Migrated"
        value={totalVU.value}
        unit={totalVU.unit}
        icon="database"
        accent="primary"
        unavailable={totalBytes.unavailable}
        tooltip="Cumulative bytes the operator has pushed to ECR, across every destination account. Resets when Prometheus retention rolls over."
      />
    </section>
  );
}

function countActive(runs: MigrationRunList | null): number {
  if (!runs) return 0;
  return runs.items.filter((mr) => {
    const p = mr.status?.phase;
    return p === "Pending" || p === "Planning" || p === "Running" || p === "Paused";
  }).length;
}

/*
 * successRateFromRuns computes the 24h success rate from MigrationRun
 * CR status, not Prometheus. See the call site for why.
 *
 * Numerator   = succeeded + skipped jobs (skipped = resumability hit,
 *               which is a success for our purposes).
 * Denominator = succeeded + skipped + failed jobs.
 *
 * We sum job-level totals across every run started in the last 24h so
 * a 1000-image run weighs more than a 1-image run. In-progress jobs
 * are excluded from both sides — they're not terminal yet, so they
 * shouldn't drag the rate down mid-run.
 *
 * Edge case: a run that failed during setup (failRun) has
 * totals.failed = planned and 0 succeeded/skipped, so it contributes
 * its planned count to the denominator as pure failure — exactly what
 * we want. A run with no totals at all but a terminal phase still
 * counts as one unit (1 fail or 1 success) so it isn't invisible.
 *
 * Returns { value: null } when there are no terminal jobs in the
 * window, which the card renders as 0%. `unavailable` is always false:
 * unlike the Prometheus cards, this never depends on Prometheus, so it
 * never degrades to "—".
 */
function successRateFromRuns(
  runs: MigrationRunList | null,
): { value: number | null; unavailable: boolean } {
  if (!runs) return { value: null, unavailable: false };

  const cutoffMs = Date.now() - 24 * 60 * 60 * 1000;
  let good = 0;
  let total = 0;

  for (const mr of runs.items) {
    const created = mr.metadata.creationTimestamp;
    if (created && Date.parse(created) < cutoffMs) continue;

    const t = mr.status?.totals;
    const succeeded = t?.succeeded ?? 0;
    const skipped = t?.skipped ?? 0;
    const failed = t?.failed ?? 0;
    const terminal = succeeded + skipped + failed;

    if (terminal > 0) {
      good += succeeded + skipped;
      total += terminal;
      continue;
    }

    // No job-level totals (e.g. a run that failed before planning, or
    // a brand-new run). Fall back to counting the run as one unit by
    // its terminal phase so it isn't silently dropped.
    const phase = mr.status?.phase;
    if (phase === "Failed") {
      total += 1;
    } else if (phase === "Succeeded") {
      good += 1;
      total += 1;
    }
  }

  if (total === 0) return { value: null, unavailable: false };
  return { value: good / total, unavailable: false };
}

interface KpiCardProps {
  label: string;
  value: string;
  /** Unit string rendered next to the value at a smaller font. */
  unit?: string;
  icon: string;
  accent?: "primary" | "secondary" | "default";
  unavailable?: boolean;
  /** Tooltip explaining the metric. Shown on hover over the label's
   *  info glyph. Skipping it when null is fine for self-explanatory
   *  cards, but every card here ships with one. */
  tooltip?: string;
}

// memo() spares unchanged cards a re-render every poll. The cards
// receive primitive props, so the default shallow comparison is
// the right semantics — when the value/unit hasn't changed, React
// skips the work entirely.
const KpiCard = memo(KpiCardImpl);

function KpiCardImpl({
  label,
  value,
  unit,
  icon,
  accent = "default",
  unavailable,
  tooltip,
}: KpiCardProps) {
  const valueClass =
    accent === "secondary"
      ? "text-secondary"
      : accent === "primary"
        ? "text-primary"
        : "text-primary";
  const wrapperClass =
    accent === "primary"
      ? "glass-panel border-primary/20 bg-primary/5"
      : "glass-panel";
  return (
    <div className={`${wrapperClass} p-4 rounded-xl flex flex-col justify-between`}>
      <div className="flex items-center gap-1">
        <span className="font-label-caps text-label-caps text-on-surface-variant uppercase">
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
      <div className="flex items-end justify-between mt-2">
        <div className="flex items-baseline gap-1.5">
          <span
            className={`font-headline-lg text-headline-lg font-code-md ${valueClass}`}
            title={unavailable ? "Prometheus is not configured" : undefined}
          >
            {unavailable ? "—" : value}
          </span>
          {!unavailable && unit && (
            <span className="font-label-caps text-label-caps text-on-surface-variant uppercase tracking-widest">
              {unit}
            </span>
          )}
        </div>
        <span className="material-symbols-outlined text-primary/40 text-[32px]">
          {icon}
        </span>
      </div>
    </div>
  );
}

/*
 * usePromScalar runs an instant Prometheus query, expects a single
 * scalar in `result[0].value[1]`, and returns its float value plus
 * an `unavailable` flag for the Prometheus-not-configured case.
 *
 * Polls every 15s. We don't use the useFetch hook because we need
 * to distinguish "configured but no data" from "not configured" —
 * the former renders 0/0%, the latter renders "—".
 */
function usePromScalar(query: string): { value: number | null; unavailable: boolean } {
  const [value, setValue] = useState<number | null>(null);
  const [unavailable, setUnavailable] = useState(false);

  useEffect(() => {
    let cancelled = false;
    const tick = async () => {
      try {
        const resp = await promQuery(query);
        if (cancelled) return;
        setUnavailable(false);
        if (resp.status !== "success" || !resp.data) {
          setValue(null);
          return;
        }
        const result = resp.data.result as PromInstantValue[];
        const v = parseFloat(result[0]?.value?.[1] ?? "");
        setValue(Number.isFinite(v) ? v : 0);
      } catch (e) {
        if (cancelled) return;
        if (e instanceof Error && isPrometheusUnreachable(e)) {
          setUnavailable(true);
          setValue(null);
        }
      }
    };
    tick();
    // Runs-list KPI cards refresh at 10s. 5s felt nominally fresher
    // but stacked with the per-row table query and the SSE-driven
    // K8s refetch it stalled the page during cutover.
    const id = window.setInterval(tick, 10_000);
    return () => {
      cancelled = true;
      window.clearInterval(id);
    };
  }, [query]);

  return { value, unavailable };
}
