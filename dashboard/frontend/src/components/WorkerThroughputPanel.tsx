import { useEffect, useState } from "react";
import { isPrometheusUnreachable } from "@/api/hooks";
import { rangeSeriesByLabel, type SeriesPoint } from "@/lib/prom";
import {
  ChartCard,
  LineChart,
  type ChartState,
  type Series,
} from "./charts/LineChart";

/*
 * WorkerThroughputPanel — per-worker-pod throughput on the run detail
 * page. PRD docs/04-prd-scale-out.md §6.11.
 *
 * Under --execution-mode=scaleout the engine's image_mover metrics
 * are emitted by N worker pods (each pushed to Pushgateway grouped
 * by job=migration_id, instance=worker_pod_name). PromQL groups
 * collapse with `sum`; we want the opposite — `sum by (instance)`
 * surfaces one line per worker so the operator can see whether
 * anti-affinity actually delivered N parallel pulls or whether
 * N-1 workers are starved.
 *
 * If the run is in-pod (no migration_id label on the metric series)
 * the rangeSeriesByLabel returns empty, and the chart falls back to
 * an explanatory note.
 */

const WINDOW_SECONDS = 60 * 60; // 1h fallback when run bounds unknown
const STEP_SECONDS = 30; // fine enough that short runs yield several points

// Five-color rotation. The chart renders one line per worker pod;
// runs with parallelism > 5 will reuse colors. We deliberately don't
// scale the palette to N because the goal is to read divergence at
// a glance, not to identify specific workers — the legend strips
// the long pod-name suffix to keep things skimmable.
const PALETTE = ["#8ed5ff", "#bdc2ff", "#ffb4ab", "#9ee0bd", "#f5b769"];

interface Props {
  migrationID: string;
  /** Poll while live; fetch once and freeze when the run is terminal. */
  live?: boolean;
  /** Run start/completion (ISO-8601). Anchors the rate window so the
   *  per-worker throughput freezes at completion instead of decaying
   *  to zero — same rationale as ChartsPanel. */
  startedAt?: string;
  completedAt?: string;
}

export function WorkerThroughputPanel({
  migrationID,
  live = true,
  startedAt,
  completedAt,
}: Props) {
  const [state, setState] = useState<ChartState>({ kind: "loading" });
  const [series, setSeries] = useState<Series[]>([]);

  useEffect(() => {
    if (!migrationID) {
      setState({ kind: "ok" });
      setSeries([]);
      return;
    }
    let cancelled = false;
    const tick = async () => {
      // End-anchored to completedAt (see ChartsPanel) so the per-worker
      // rate freezes at the run's true shape rather than decaying.
      const nowSec = Math.floor(Date.now() / 1000);
      const completedSec = completedAt ? Math.floor(Date.parse(completedAt) / 1000) : 0;
      const startedSec = startedAt ? Math.floor(Date.parse(startedAt) / 1000) : 0;
      // +60s grace past completedAt so the [1m] rate window still
      // anchors a point over the run's final minute (see ChartsPanel).
      const end = completedSec > 0 ? completedSec + 60 : nowSec;
      const start = startedSec > 0 ? startedSec - 60 : end - WINDOW_SECONDS;
      try {
        // sum by (instance) collapses status/dest_account but keeps
        // the per-pod axis. The migration_id filter scopes the query
        // to this run; workers emit it as an explicit Pushgateway
        // grouping key (pkg/mover/run/pushmetrics.go) so the label is
        // present on every series Prometheus scrapes.
        // In-pod mode currently lacks the label (operator's /metrics
        // doesn't tag by migration_id), so this query naturally
        // excludes those series and the panel renders its empty-state
        // note for in-pod runs.
        // Cumulative per-worker counter (not rate): plots from the first
        // scrape and climbs cleanly through the run, where rate([1m])
        // needs 2 scrapes and only appears near completion on short runs.
        const byInstance = await rangeSeriesByLabel(
          `sum by (instance) (image_mover_jobs_total{migration_id="${escape(
            migrationID,
          )}",status="Succeeded"})`,
          start,
          end,
          STEP_SECONDS,
          "instance",
        );
        if (cancelled) return;
        setSeries(toSeries(byInstance));
        setState({ kind: "ok" });
      } catch (e) {
        if (cancelled) return;
        if (e instanceof Error && isPrometheusUnreachable(e)) {
          setState({ kind: "unavailable" });
        } else {
          setState({
            kind: "error",
            message: e instanceof Error ? e.message : String(e),
          });
        }
      }
    };
    tick();
    // Terminal: keep polling ~90s so the lagging final pushgateway
    // values land before freezing (see ChartsPanel rationale).
    if (!live) {
      let polls = 0;
      const graceId = window.setInterval(() => {
        tick();
        if (++polls >= 18) window.clearInterval(graceId);
      }, 5_000);
      return () => {
        cancelled = true;
        window.clearInterval(graceId);
      };
    }
    // 5s while live, matching analytics LIVE + ChartsPanel.
    const id = window.setInterval(tick, 5_000);
    return () => {
      cancelled = true;
      window.clearInterval(id);
    };
  }, [migrationID, live, startedAt, completedAt]);

  const noData = state.kind === "ok" && series.length === 0;

  return (
    <ChartCard
      title="Per-worker throughput (cumulative succeeded)"
      legend={series.map((s) => ({ name: s.name, color: s.color }))}
      state={state}
    >
      {noData ? (
        <NoWorkerSeriesNote />
      ) : (
        <LineChart series={series} unit="jobs" />
      )}
    </ChartCard>
  );
}

function NoWorkerSeriesNote() {
  return (
    <div className="px-4 py-6 text-on-surface-variant text-body-sm">
      No per-worker throughput data yet. Worker pods push to the
      Pushgateway every few seconds and Prometheus scrapes it on an
      interval, so the first points appear shortly after the first
      worker starts. If this persists, check the pre-flight tile on the
      runs page for Pushgateway reachability (and note in-pod runs emit
      no per-worker series).
    </div>
  );
}

function toSeries(byInstance: Map<string, SeriesPoint[]>): Series[] {
  return [...byInstance.entries()]
    .sort(([a], [b]) => a.localeCompare(b))
    .map(([instance, points], idx) => ({
      name: shortenInstance(instance),
      color: PALETTE[idx % PALETTE.length],
      points,
    }));
}

// Worker pod names look like
//   image-mover-worker-smoke-bulk-1779466469-lg8qv
// Drop everything before the last segment to keep the legend
// readable; the full name is in the worker fleet panel anyway.
function shortenInstance(instance: string): string {
  const lastDash = instance.lastIndexOf("-");
  if (lastDash < 0) return instance;
  return instance.slice(lastDash + 1);
}

function escape(s: string): string {
  // Prometheus label values are quoted; backslash and double-quote
  // need escaping. We don't construct labels from arbitrary input
  // (migration IDs are 1-64 chars of alnum + a few specials per the
  // CRD validation), but the escape is cheap insurance.
  return s.replace(/\\/g, "\\\\").replace(/"/g, '\\"');
}

