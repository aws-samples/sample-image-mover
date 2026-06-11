import { useEffect, useState } from "react";
import { Link } from "react-router-dom";
import { isPrometheusUnreachable } from "@/api/hooks";
import type { MigrationRun, MigrationRunList } from "@/api/types";
import { formatRate, formatRelative } from "@/lib/format";
import { rangeSeries, type SeriesPoint } from "@/lib/prom";
import { PhasePill } from "./PhasePill";
import { Sparkline } from "./charts/Sparkline";

/*
 * ActiveRunTiles — small-multiples replacing the worker-nodes
 * table from the analytics mock (PRD §6.4 NG4).
 *
 * One tile per non-terminal MigrationRun:
 *   - migration_id (linked to detail page)
 *   - phase pill
 *   - last-hour throughput sparkline (operator-wide aggregate
 *     until the engine adds the migration_id Prom label — v2)
 *   - "now" throughput value
 *
 * If there are no active runs the panel says so rather than
 * collapsing — a "0 active" state is meaningful information,
 * not an empty void.
 */

interface Props {
  runs: MigrationRunList | null;
}

const HOUR_SECONDS = 60 * 60;
const STEP_SECONDS = 60;

export function ActiveRunTiles({ runs }: Props) {
  const active = filterActive(runs);
  const [sparkPoints, setSparkPoints] = useState<SeriesPoint[]>([]);
  const [throughputNow, setThroughputNow] = useState<number | null>(null);
  const [unavailable, setUnavailable] = useState(false);

  useEffect(() => {
    let cancelled = false;
    const tick = async () => {
      const end = Math.floor(Date.now() / 1000);
      const start = end - HOUR_SECONDS;
      try {
        const series = await rangeSeries(
          `sum(rate(image_mover_jobs_total[2m]))`,
          start,
          end,
          STEP_SECONDS,
        );
        if (cancelled) return;
        setSparkPoints(series);
        setThroughputNow(series[series.length - 1]?.v ?? 0);
        setUnavailable(false);
      } catch (e) {
        if (cancelled) return;
        if (e instanceof Error && isPrometheusUnreachable(e)) {
          setUnavailable(true);
        }
      }
    };
    tick();
    const id = window.setInterval(tick, 30_000);
    return () => {
      cancelled = true;
      window.clearInterval(id);
    };
  }, []);

  return (
    <section className="glass-panel rounded-xl">
      <div className="px-4 py-3 border-b border-outline-variant flex items-center justify-between bg-surface-container-low">
        <h3 className="font-headline-md text-headline-md">Active runs</h3>
        <span className="font-label-caps text-label-caps text-on-surface-variant uppercase tracking-widest">
          {active.length} active
        </span>
      </div>
      {active.length === 0 ? (
        <p className="px-4 py-6 text-on-surface-variant text-body-sm">
          {"No active MigrationRuns. Active = phase ∈ {Pending, Planning, Running, Paused}."}
        </p>
      ) : (
        <div className="p-4 grid grid-cols-1 md:grid-cols-2 lg:grid-cols-3 gap-3">
          {active.map((mr) => (
            <Tile
              key={`${mr.metadata.namespace}/${mr.metadata.name}`}
              run={mr}
              spark={sparkPoints}
              throughputNow={throughputNow}
              unavailable={unavailable}
            />
          ))}
        </div>
      )}
    </section>
  );
}

function Tile({
  run,
  spark,
  throughputNow,
  unavailable,
}: {
  run: MigrationRun;
  spark: SeriesPoint[];
  throughputNow: number | null;
  unavailable: boolean;
}) {
  return (
    <Link
      to={`/runs/${encodeURIComponent(run.metadata.namespace)}/${encodeURIComponent(run.metadata.name)}`}
      className="bg-surface-container-low border border-outline-variant rounded-lg p-3 hover:border-primary/50 transition-colors flex flex-col gap-2"
    >
      <div className="flex items-start justify-between gap-2">
        <div className="min-w-0 flex-1">
          <p className="font-code-md text-code-md text-primary truncate">
            {run.spec.migrationId}
          </p>
          <p className="text-[10px] text-on-surface-variant uppercase tracking-widest mt-0.5">
            {formatRelative(run.metadata.creationTimestamp)}
          </p>
        </div>
        <PhasePill phase={run.status?.phase} />
      </div>
      <div className="flex items-end justify-between gap-2">
        <span className="font-code-md text-code-md text-on-surface">
          {unavailable ? "—" : formatRate(throughputNow)}
        </span>
        <Sparkline points={spark} color="#8ed5ff" className="h-8 w-24" />
      </div>
    </Link>
  );
}

function filterActive(runs: MigrationRunList | null): MigrationRun[] {
  if (!runs) return [];
  return runs.items.filter((mr) => {
    const p = mr.status?.phase;
    return p === "Pending" || p === "Planning" || p === "Running" || p === "Paused";
  });
}
