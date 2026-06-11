import { useEffect, useState } from "react";
import { isPrometheusUnreachable } from "@/api/hooks";
import { rangeSeries } from "@/lib/prom";
import {
  ChartCard,
  LineChart,
  type ChartState,
  type Series,
} from "./charts/LineChart";

/*
 * ChartsPanel — three time-series for the run detail page (PRD §6.3
 * "Charts").
 *
 *   1. Jobs/sec by status (succeeded/skipped/failed) — point-in-time rate
 *   2. p50 / p95 job duration over the run (line)
 *   3. Throttle/sec vs rate-limited/sec
 *
 * IMPORTANT — live rate, frozen at completion:
 * These show rate() (velocity), which is the useful "what's happening
 * now" view for a live run. The catch: scaleout workers push to the
 * Pushgateway then exit, and the Pushgateway holds each finished
 * worker's final counter flat forever (nothing calls pusher.Delete).
 * A rate query that runs PAST the run's completion therefore reads 0 —
 * the counter stopped changing — which made earlier rate-based charts
 * blank out the moment a run finished.
 *
 * The fix is to anchor the range query's END to the run's completedAt
 * (falling back to now while live). Every plotted point is then a rate
 * evaluated DURING the active run, so the series shows real velocity
 * and simply stops advancing — frozen at its true final shape — once
 * the run completes. No decay to zero, because we never query past the
 * end of the run. See the window computation in the effect below.
 *
 * Latency is a run-wide percentile (no rate wrapper): the accumulated
 * histogram is correct both live and after completion.
 *
 * When migrationID is supplied, every query is scoped to this run
 * via the worker-emitted `migration_id` label (Pushgateway grouping
 * key, applied to every metric in the worker's registry). When
 * empty, queries stay operator-wide — but note this panel is only
 * mounted from the run detail page with a migrationID; the analytics
 * page uses JobsByStatusChart/ThrottlingChart instead.
 */

const WINDOW_SECONDS = 60 * 60; // 1h fallback when run bounds unknown
// Step must be fine enough that a short run still yields several points.
// Prometheus scrapes the pushgateway every 15s, so a 30s step keeps the
// rate line readable for runs that last only a couple of minutes while
// staying cheap for long runs (a 1h window at 30s is 120 points).
const STEP_SECONDS = 30;

interface ChartsPanelProps {
  /** When set, every query filters by `migration_id="<id>"`. Empty
   *  string falls back to operator-wide queries. */
  migrationID?: string;
  /** While true, the panel re-polls every 60s. When false (the run
   *  reached a terminal phase) it fetches once and stops — a finished
   *  run's metrics don't change. Defaults to true so the analytics
   *  page (which never passes it) keeps polling. */
  live?: boolean;
  /** Run start (ISO-8601). Anchors the rate query window's left edge.
   *  Falls back to a 1h lookback when absent. */
  startedAt?: string;
  /** Run completion (ISO-8601). When set, the rate query window ENDS
   *  here instead of "now", so the jobs/sec and throttle/sec series
   *  show the run's real velocity frozen at completion — no decay to
   *  zero from the pushgateway holding the finished counter. */
  completedAt?: string;
}

export function ChartsPanel({
  migrationID = "",
  live = true,
  startedAt,
  completedAt,
}: ChartsPanelProps = {}) {
  const [state, setState] = useState<ChartState>({ kind: "loading" });
  const [jobs, setJobs] = useState<Series[]>([]);
  const [latency, setLatency] = useState<Series[]>([]);
  const [throttling, setThrottling] = useState<Series[]>([]);
  const [lastUpdated, setLastUpdated] = useState<number | null>(null);

  useEffect(() => {
    let cancelled = false;
    // PromQL helper: builds a `{key="value", ...}` selector string
    // augmented with migration_id when set. Empty migrationID
    // returns the original baseline (operator-wide).
    const sel = (extra: string): string => {
      const parts: string[] = [];
      if (migrationID) {
        parts.push(`migration_id="${migrationID.replace(/"/g, '\\"')}"`);
      }
      if (extra) parts.push(extra);
      return parts.length === 0 ? "" : `{${parts.join(",")}}`;
    };
    const tick = async () => {
      // Window: anchored to the run's lifetime when we know it.
      //   end   = completedAt + 60s grace if finished, else now.
      //   start = startedAt minus a 60s lead-in, else a 1h lookback.
      //
      // Why the grace and lead-in: the rate() window is [1m], so to get
      // a non-zero rate point at time T we need counter samples in
      // [T-60s, T]. Without the lead-in the first point of the run has
      // no prior sample and reads 0; without the trailing grace the
      // LAST minute of the run's climb never anchors a point (the run
      // ends before a point T whose [1m] window covers it). Extending
      // 60s past completedAt lets rate() see the final climb. It does
      // NOT reintroduce decay: the counter is flat after completion, so
      // points beyond ~60s past the end would read 0 — but we stop at
      // exactly +60s, capturing the tail and nothing more.
      const nowSec = Math.floor(Date.now() / 1000);
      const completedSec = completedAt ? Math.floor(Date.parse(completedAt) / 1000) : 0;
      const startedSec = startedAt ? Math.floor(Date.parse(startedAt) / 1000) : 0;
      const end = completedSec > 0 ? completedSec + 60 : nowSec;
      const start = startedSec > 0 ? startedSec - 60 : end - WINDOW_SECONDS;
      try {
        const [s, sk, f, p50, p95, throttleR, rlR] = await Promise.all([
          // CUMULATIVE counters (not rate). Measured tradeoff: for a ~60s
          // run, rate([1m]) needs 2 scrapes before its first non-zero
          // point (~+45s), so the line only appears near completion. The
          // raw counter is plottable from the FIRST scrape (~+30s) and
          // climbs cleanly throughout — and unlike rate it doesn't decay
          // to zero after the run ends, so it stays correct when frozen.
          rangeSeries(
            `sum(image_mover_jobs_total${sel(`status="Succeeded"`)})`,
            start,
            end,
            STEP_SECONDS,
          ),
          rangeSeries(
            `sum(image_mover_jobs_total${sel(`status="Skipped"`)})`,
            start,
            end,
            STEP_SECONDS,
          ),
          rangeSeries(
            `sum(image_mover_jobs_total${sel(`status="Failed"`)})`,
            start,
            end,
            STEP_SECONDS,
          ),
          // Latency stays a run-wide percentile (no rate): the
          // accumulated histogram is correct live and after completion.
          rangeSeries(
            `histogram_quantile(0.50, sum by (le) (image_mover_job_duration_seconds_bucket${sel("")}))`,
            start,
            end,
            STEP_SECONDS,
          ),
          rangeSeries(
            `histogram_quantile(0.95, sum by (le) (image_mover_job_duration_seconds_bucket${sel("")}))`,
            start,
            end,
            STEP_SECONDS,
          ),
          // Cumulative (not rate) for the same reason as jobs above.
          rangeSeries(
            `sum(image_mover_throttle_total${sel("")})`,
            start,
            end,
            STEP_SECONDS,
          ),
          rangeSeries(
            `sum(image_mover_rate_limited_total${sel(`kind="dest"`)})`,
            start,
            end,
            STEP_SECONDS,
          ),
        ]);
        if (cancelled) return;
        setJobs([
          { name: "Succeeded", color: "#8ed5ff", points: s },
          { name: "Skipped", color: "#bdc2ff", points: sk },
          { name: "Failed", color: "#ffb4ab", points: f },
        ]);
        setLatency([
          { name: "p50", color: "#bdc2ff", points: p50 },
          { name: "p95", color: "#8ed5ff", points: p95 },
        ]);
        setThrottling([
          { name: "Rate-limited (operator)", color: "#8ed5ff", points: rlR },
          { name: "Throttle (429s upstream)", color: "#ffb4ab", points: throttleR },
        ]);
        setLastUpdated(Date.now());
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
    // While live, poll at 5s — matching the analytics page's LIVE mode,
    // which updates in near-real-time. (Prometheus already has the data
    // within a scrape; the runs page just felt slow because it polled
    // at 15-60s while analytics polled at 5s.) Prometheus de-dupes:
    // polling faster than the 15s scrape just re-fetches the same
    // series cheaply. Chart.js animation is off and useFetch no longer
    // flips loading on refresh, so 5s repaints are flicker-free.
    //
    // When terminal we DON'T stop immediately: the CR phase flips to
    // Succeeded the moment the operator observes it, but the workers'
    // final metric push + the next pushgateway scrape lag by up to
    // ~15s. Stopping at once froze the panel on a stale mid-run count
    // (e.g. "69 of 80"). Instead we keep polling for a short grace
    // period so the lagging final values land, then stop.
    if (!live) {
      let polls = 0;
      const graceId = window.setInterval(() => {
        tick();
        // ~18 polls × 5s = 90s grace, comfortably past the scrape lag.
        if (++polls >= 18) window.clearInterval(graceId);
      }, 5_000);
      return () => {
        cancelled = true;
        window.clearInterval(graceId);
      };
    }
    const id = window.setInterval(tick, 5_000);
    return () => {
      cancelled = true;
      window.clearInterval(id);
    };
  }, [migrationID, live, startedAt, completedAt]);

  return (
    <section className="grid grid-cols-1 lg:grid-cols-2 gap-3">
      <ChartCard
        title="Jobs by status (cumulative)"
        legend={jobs.map((s) => ({ name: s.name, color: s.color }))}
        state={state}
        lastUpdated={lastUpdated}
        frozen={!live}
      >
        <LineChart series={jobs} unit="jobs" />
      </ChartCard>

      <ChartCard
        title="Job latency (run percentiles)"
        legend={latency.map((s) => ({ name: s.name, color: s.color }))}
        state={state}
        lastUpdated={lastUpdated}
        frozen={!live}
      >
        <LineChart series={latency} unit="s" />
      </ChartCard>

      <div className="lg:col-span-2">
        <ChartCard
          title="Throttling: operator rate-limit vs upstream 429s (cumulative)"
          legend={throttling.map((s) => ({ name: s.name, color: s.color }))}
          state={state}
          lastUpdated={lastUpdated}
          frozen={!live}
        >
          <LineChart series={throttling} unit="events" />
        </ChartCard>
        {state.kind === "ok" && !hasThrottlingData(throttling) && (
          <p className="px-1 pt-1.5 text-label-caps font-label-caps uppercase text-on-surface-variant">
            Collecting — 0 events so far. The rate limiter blocks only when
            jobs arrive faster than perDestAccountPushesPerSec, and upstream
            throttle counts 429s from ECR; both are expected to be zero at
            low volume.
          </p>
        )}
      </div>
    </section>
  );
}

// hasThrottlingData reports whether either throttling series has any
// non-zero point. Drives the "Collecting — 0 events so far" caption:
// instead of replacing the chart with an empty-state (which read as
// "broken"), we keep the zero baseline visible, show the live badge,
// and add a caption that names WHY it's zero.
function hasThrottlingData(series: Series[]): boolean {
  return series.some((s) => s.points.some((p) => p.v > 0));
}
