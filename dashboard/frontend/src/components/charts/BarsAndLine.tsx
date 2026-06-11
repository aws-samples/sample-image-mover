import { memo, useMemo } from "react";
import { type ChartOptions } from "chart.js";
import { Chart } from "react-chartjs-2";
import type { SeriesPoint } from "@/lib/prom";
import { ensureChartJSRegistered } from "./setup";

ensureChartJSRegistered();

/*
 * BarsAndLine — Chart.js mixed chart with bars + a dashed line on
 * the same axis. Used by the analytics page's Throttling Analysis
 * (PRD §6.4):
 *   bars = operator self-throttle (rate_limited_total)
 *   line = upstream 429s (throttle_total)
 *
 * Same y-axis on purpose — both series are per-second counts and
 * an operator wants to compare them at the same scale.
 */

interface Props {
  bars: { name: string; color: string; points: SeriesPoint[] };
  line: { name: string; color: string; points: SeriesPoint[] };
  unit: string;
}

function BarsAndLineImpl({ bars, line, unit }: Props) {
  const data = useMemo(
    () => ({
      datasets: [
        {
          type: "bar" as const,
          label: bars.name,
          data: bars.points.map((p) => ({ x: p.t * 1000, y: p.v })),
          backgroundColor: bars.color + "40", // ~25% alpha
          borderColor: bars.color,
          borderWidth: 1,
        },
        {
          type: "line" as const,
          label: line.name,
          data: line.points.map((p) => ({ x: p.t * 1000, y: p.v })),
          borderColor: line.color,
          borderWidth: 1.75,
          borderDash: [4, 2],
          pointRadius: 0,
          pointHoverRadius: 3,
          fill: false,
          tension: 0,
        },
      ],
    }),
    [bars, line],
  );

  const options = useMemo<ChartOptions>(
    () => ({
      responsive: true,
      maintainAspectRatio: false,
      animation: false,
      interaction: { mode: "nearest", intersect: false, axis: "x" },
      plugins: {
        legend: { display: false },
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

  return <Chart type="bar" data={data} options={options} />;
}

export const BarsAndLine = memo(BarsAndLineImpl);
