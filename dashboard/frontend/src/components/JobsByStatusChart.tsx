import { useEffect, useState } from "react";
import { isPrometheusUnreachable } from "@/api/hooks";
import { rangeSeries } from "@/lib/prom";
import {
  ChartCard,
  LineChart,
  type ChartState,
  type Series,
} from "./charts/LineChart";
import type { WindowChoice } from "./TimeWindow";

/*
 * JobsByStatusChart — analytics page chart showing jobs/sec across
 * the operator broken down by terminal status. Same query shape as
 * the run-detail Jobs panel but driven by the time-window selector.
 *
 * Filled-area treatment (PRD §6.4 mock equivalent) makes "majority
 * succeeded with a sliver of failed" pop visually.
 */

interface Props {
  window: WindowChoice;
}

export function JobsByStatusChart({ window: w }: Props) {
  const [state, setState] = useState<ChartState>({ kind: "loading" });
  const [series, setSeries] = useState<Series[]>([]);

  useEffect(() => {
    let cancelled = false;
    const tick = async () => {
      const end = Math.floor(Date.now() / 1000);
      const start = end - w.windowSec;
      try {
        const [s, sk, f] = await Promise.all([
          rangeSeries(
            `sum(rate(image_mover_jobs_total{status="Succeeded"}[2m]))`,
            start,
            end,
            w.stepSec,
          ),
          rangeSeries(
            `sum(rate(image_mover_jobs_total{status="Skipped"}[2m]))`,
            start,
            end,
            w.stepSec,
          ),
          rangeSeries(
            `sum(rate(image_mover_jobs_total{status="Failed"}[2m]))`,
            start,
            end,
            w.stepSec,
          ),
        ]);
        if (cancelled) return;
        setSeries([
          { name: "Succeeded", color: "#8ed5ff", points: s },
          { name: "Skipped", color: "#bdc2ff", points: sk },
          { name: "Failed", color: "#ffb4ab", points: f },
        ]);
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
    const id = window.setInterval(tick, w.refreshIntervalMs);
    return () => {
      cancelled = true;
      window.clearInterval(id);
    };
  }, [w]);

  return (
    <ChartCard
      title="Jobs/sec by status"
      legend={series.map((s) => ({ name: s.name, color: s.color }))}
      state={state}
    >
      <LineChart series={series} unit="j/s" filled />
    </ChartCard>
  );
}
