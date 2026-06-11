import { useEffect, useState } from "react";
import { isPrometheusUnreachable } from "@/api/hooks";
import { rangeSeries, type SeriesPoint } from "@/lib/prom";
import { BarsAndLine } from "./charts/BarsAndLine";
import { ChartCard, type ChartState } from "./charts/LineChart";
import type { WindowChoice } from "./TimeWindow";

/*
 * ThrottlingChart — analytics page's headline throttling visual
 * (PRD §6.4).
 *
 * Two series rendered together:
 *   Bars (operator self-throttle, proactive): rate_limited_total.
 *     Climbing rate means the engine is absorbing spikes BEFORE
 *     they reach ECR — a healthy signal that the dest-account rate
 *     limiter is doing its job.
 *   Line (upstream 429s observed): throttle_total. Climbing rate
 *     means ECR pushed back. If this is non-zero AND the bars are
 *     near zero, the rate limiter is set too high.
 *
 * Worth restating: the analytics-page MOCK had these labels
 * REVERSED. PRD §6.4 explicitly calls this out. We get it right.
 */

interface Props {
  window: WindowChoice;
}

export function ThrottlingChart({ window: w }: Props) {
  const [state, setState] = useState<ChartState>({ kind: "loading" });
  const [bars, setBars] = useState<SeriesPoint[]>([]);
  const [line, setLine] = useState<SeriesPoint[]>([]);
  const [lastUpdated, setLastUpdated] = useState<number | null>(null);

  useEffect(() => {
    let cancelled = false;
    const tick = async () => {
      const end = Math.floor(Date.now() / 1000);
      const start = end - w.windowSec;
      try {
        const [rlR, throttleR] = await Promise.all([
          rangeSeries(
            `sum(rate(image_mover_rate_limited_total{kind="dest"}[5m]))`,
            start,
            end,
            w.stepSec,
          ),
          rangeSeries(
            `sum(rate(image_mover_throttle_total[5m]))`,
            start,
            end,
            w.stepSec,
          ),
        ]);
        if (cancelled) return;
        setBars(rlR);
        setLine(throttleR);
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
    const id = window.setInterval(tick, w.refreshIntervalMs);
    return () => {
      cancelled = true;
      window.clearInterval(id);
    };
  }, [w]);

  return (
    <ChartCard
      title="Throttling: operator rate-limit (bars) vs upstream 429s (line)"
      legend={[
        { name: "Rate-limited (operator, proactive)", color: "#8ed5ff" },
        { name: "Throttle (upstream 429s)", color: "#ffb4ab" },
      ]}
      state={state}
      legendFilled={false}
      lastUpdated={lastUpdated}
    >
      <BarsAndLine
        bars={{ name: "Rate-limited", color: "#8ed5ff", points: bars }}
        line={{ name: "Throttle", color: "#ffb4ab", points: line }}
        unit="req/s"
      />
    </ChartCard>
  );
}
