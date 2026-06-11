import { memo, useEffect, useMemo, useRef, useState } from "react";
import { Chart as ChartInstance, type ChartOptions } from "chart.js";
import { Chart } from "react-chartjs-2";
import type { SeriesPoint } from "@/lib/prom";
import { ensureChartJSRegistered } from "./setup";

ensureChartJSRegistered();

/*
 * LineChart — Chart.js-backed multi-series line chart.
 *
 * Replaces the hand-rolled SVG version. Canvas rendering doesn't
 * stall the main thread when the data updates mid-scroll, and we
 * get hover tooltips for free.
 *
 * The component is memoized: a parent re-render with the same
 * `series` reference doesn't repaint the canvas. Memoization
 * comparison is shallow on the series array — callers should
 * preserve the array identity across polls when the data hasn't
 * changed (or just rely on Chart.js's internal data-diffing,
 * which is what the comparator below assumes).
 */

export interface Series {
  name: string;
  /** Stroke color in CSS form. */
  color: string;
  points: SeriesPoint[];
}

interface Props {
  series: Series[];
  /** Unit string appended to y-axis tick labels (e.g. "j/s", "s"). */
  unit: string;
  /** When true, fill the area under each line with a translucent palette. */
  filled?: boolean;
}

function LineChartImpl({ series, unit, filled = false }: Props) {
  const data = useMemo(
    () => ({
      datasets: series.map((s) => ({
        label: s.name,
        data: s.points.map((p) => ({ x: p.t * 1000, y: p.v })),
        borderColor: s.color,
        backgroundColor: filled ? s.color + "33" : s.color,
        borderWidth: 1.5,
        pointRadius: 0,
        pointHoverRadius: 3,
        fill: filled ? "origin" : false,
        tension: 0.25,
      })),
    }),
    [series, filled],
  );

  const options = useMemo<ChartOptions<"line">>(
    () => ({
      responsive: true,
      maintainAspectRatio: false,
      animation: false,
      interaction: { mode: "nearest", intersect: false, axis: "x" },
      plugins: {
        legend: { display: false }, // ChartCard renders the legend itself.
        tooltip: {
          callbacks: {
            label: (ctx) => {
              const v = ctx.parsed.y;
              if (v == null) return `${ctx.dataset.label}: —`;
              const formatted =
                v < 1 ? v.toFixed(2) : v < 100 ? v.toFixed(1) : Math.round(v);
              return `${ctx.dataset.label}: ${formatted} ${unit}`;
            },
          },
        },
      },
      scales: {
        x: {
          type: "time",
          time: { unit: "minute", displayFormats: { minute: "HH:mm" } },
          grid: { color: "#3e484f33" },
          ticks: { maxTicksLimit: 4 },
        },
        y: {
          beginAtZero: true,
          grid: { color: "#3e484f33" },
          ticks: {
            callback: (val) => `${val} ${unit}`,
          },
        },
      },
    }),
    [unit],
  );

  // Use the generic Chart so type "line" is the chart kind.
  const ref = useRef<ChartInstance<"line"> | null>(null);
  return <Chart ref={ref} type="line" data={data} options={options} />;
}

export const LineChart = memo(LineChartImpl);

/*
 * ChartCard — common chrome for any chart panel: title, legend,
 * height-locked viewport, state-driven fallback. Both the run
 * detail's ChartsPanel and the analytics page render through this.
 */
export type ChartState =
  | { kind: "loading" }
  | { kind: "ok" }
  | { kind: "unavailable" }
  // "empty" = Prometheus answered fine, but every series is all-zero /
  // has no samples. Distinct from "unavailable" (Prometheus down) so a
  // legitimately-quiet metric reads as "nothing happened" rather than
  // a broken panel.
  | { kind: "empty"; message?: string }
  | { kind: "error"; message: string };

interface ChartCardProps {
  title: string;
  legend: { name: string; color: string }[];
  state: ChartState;
  children: React.ReactNode;
  /** When set, swap the line glyph in the legend for a filled square. */
  legendFilled?: boolean;
  /** Epoch-ms of the last successful poll. When provided, the header
   *  shows a "live · updated Ns ago" badge (or a static "frozen" badge
   *  when `frozen` is set) so users can see whether the chart is
   *  actively collecting. Omit to hide the badge. */
  lastUpdated?: number | null;
  /** When true, the run is terminal: the chart data is frozen at
   *  completion and the panel has stopped polling. The badge shows a
   *  static "frozen · complete" instead of the live/stale ticker. */
  frozen?: boolean;
}

export function ChartCard({
  title,
  legend,
  state,
  children,
  legendFilled = false,
  lastUpdated,
  frozen = false,
}: ChartCardProps) {
  return (
    <div className="glass-panel rounded-xl p-4 space-y-3">
      <div className="flex items-center justify-between flex-wrap gap-2">
        <div className="flex items-center gap-2">
          <h3 className="font-body-md text-body-md font-bold text-on-surface">
            {title}
          </h3>
          {lastUpdated != null && state.kind !== "unavailable" && (
            <FreshnessBadge lastUpdated={lastUpdated} frozen={frozen} />
          )}
        </div>
        <div className="flex flex-wrap gap-3">
          {legend.map((l) => (
            <span key={l.name} className="inline-flex items-center gap-1.5">
              {legendFilled ? (
                <span
                  className="inline-block w-3 h-3 rounded-sm"
                  style={{ background: l.color, opacity: 0.5 }}
                />
              ) : (
                <span
                  className="inline-block w-3 h-0.5"
                  style={{ background: l.color }}
                />
              )}
              <span className="font-label-caps text-label-caps text-on-surface-variant uppercase">
                {l.name}
              </span>
            </span>
          ))}
        </div>
      </div>
      <div className="h-[220px] relative">
        {state.kind === "loading" && (
          <p className="text-body-sm text-on-surface-variant">Loading…</p>
        )}
        {state.kind === "unavailable" && (
          <p className="text-body-sm text-on-surface-variant">
            Prometheus not configured.
          </p>
        )}
        {state.kind === "empty" && (
          <div className="h-full flex items-center justify-center">
            <p className="text-body-sm text-on-surface-variant text-center">
              {state.message ?? "No data in this window."}
            </p>
          </div>
        )}
        {state.kind === "error" && (
          <p className="text-body-sm text-error">{state.message}</p>
        )}
        {state.kind === "ok" && children}
      </div>
    </div>
  );
}

/*
 * FreshnessBadge — a small "Live · updated Ns ago" pill with a pulsing
 * dot. It exists so a chart whose data is legitimately all-zero (a
 * quiet throttling chart) still gives a clear visual signal that the
 * dashboard is actively polling — "zero, and current" rather than the
 * ambiguous "blank, maybe broken." The relative time re-renders on its
 * own 1s ticker so the "Ns ago" counts up between the parent's polls.
 */
function FreshnessBadge({
  lastUpdated,
  frozen = false,
}: {
  lastUpdated: number;
  frozen?: boolean;
}) {
  const [, force] = useState(0);
  useEffect(() => {
    // No ticker when frozen — the label is static, nothing to count up.
    if (frozen) return;
    const id = window.setInterval(() => force((n) => n + 1), 1000);
    return () => window.clearInterval(id);
  }, [frozen]);

  // Terminal run: data is frozen at completion and polling has stopped.
  // Show a steady "frozen · complete" with a solid (non-pulsing) dot,
  // never "live" or "stale".
  if (frozen) {
    return (
      <span
        className="inline-flex items-center gap-1.5 text-label-caps font-label-caps uppercase text-on-surface-variant"
        title="Run complete — metrics frozen at completion"
      >
        <span className="relative inline-flex h-2 w-2 rounded-full bg-on-surface-variant/50" />
        frozen · complete
      </span>
    );
  }

  const agoSec = Math.max(0, Math.round((Date.now() - lastUpdated) / 1000));
  const label =
    agoSec < 2 ? "just now" : agoSec < 60 ? `${agoSec}s ago` : `${Math.floor(agoSec / 60)}m ago`;
  // Dot turns amber if a poll is overdue (>90s since last success), so
  // a genuinely stalled feed is still distinguishable from a live one.
  const stale = agoSec > 90;

  return (
    <span
      className="inline-flex items-center gap-1.5 text-label-caps font-label-caps uppercase text-on-surface-variant"
      title={`Last successful poll: ${new Date(lastUpdated).toLocaleTimeString()}`}
    >
      <span className="relative flex h-2 w-2">
        {!stale && (
          <span className="absolute inline-flex h-full w-full animate-ping rounded-full bg-secondary opacity-60" />
        )}
        <span
          className={`relative inline-flex h-2 w-2 rounded-full ${stale ? "bg-tertiary" : "bg-secondary"}`}
        />
      </span>
      {stale ? `stale · ${label}` : `live · updated ${label}`}
    </span>
  );
}
