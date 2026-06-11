import { memo, useMemo } from "react";
import { type ChartOptions } from "chart.js";
import { Chart } from "react-chartjs-2";
import type { SeriesPoint } from "@/lib/prom";
import { ensureChartJSRegistered } from "./setup";

ensureChartJSRegistered();

/*
 * Sparkline — tiny axis-less line for KPI cards. No tooltip, no
 * grid; just a stroke + filled area. Sized by the parent's
 * className (default 32px tall × 64px wide).
 */

interface Props {
  points: SeriesPoint[];
  color: string;
  className?: string;
}

function SparklineImpl({ points, color, className = "h-8 w-16" }: Props) {
  const data = useMemo(
    () => ({
      datasets: [
        {
          data: points.map((p) => ({ x: p.t * 1000, y: p.v })),
          borderColor: color,
          backgroundColor: color + "30",
          borderWidth: 1.5,
          pointRadius: 0,
          fill: "origin" as const,
          tension: 0.25,
        },
      ],
    }),
    [points, color],
  );

  const options = useMemo<ChartOptions<"line">>(
    () => ({
      responsive: true,
      maintainAspectRatio: false,
      animation: false,
      plugins: {
        legend: { display: false },
        tooltip: { enabled: false },
      },
      scales: {
        x: { type: "time", display: false },
        y: { display: false, beginAtZero: true },
      },
    }),
    [],
  );

  if (points.length === 0) {
    return <div className={className} aria-hidden="true" />;
  }

  return (
    <div className={className} aria-hidden="true">
      <Chart type="line" data={data} options={options} />
    </div>
  );
}

export const Sparkline = memo(SparklineImpl);
