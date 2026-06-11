import { useEffect, useState } from "react";
import { Link } from "react-router-dom";
import { pauseMigrationRun, promQuery } from "@/api/client";
import { isPrometheusUnreachable } from "@/api/hooks";
import type { MigrationRun, PromInstantValue } from "@/api/types";
import { formatBytes, formatRate, formatRelative } from "@/lib/format";
import { PhasePill } from "./PhasePill";
import { ProgressBar } from "./ProgressBar";

interface Props {
  runs: MigrationRun[];
  onPauseChange: () => void;
  searchQuery: string;
}

/*
 * RunsTable — the main table on the runs list page.
 *
 * Visual treatment lifted from the runs-list mock (PRD §6.10):
 * stacked progress bar, monospace migration_id, hover-highlighted
 * rows, action buttons in the rightmost column. The per-row
 * throughput column queries Prometheus once for the whole table to
 * avoid N round-trips; rows look up their value via shared lookups.
 */
export function RunsTable({ runs, onPauseChange, searchQuery }: Props) {
  const filtered = filterRuns(runs, searchQuery);
  const lookupThroughput = usePromVector(
    `sum(rate(image_mover_jobs_total[2m]))`,
    "migration_id",
  );
  const lookupBytes = usePromVector(
    `sum(image_mover_bytes_copied_total)`,
    "migration_id",
  );

  if (filtered.length === 0) {
    return (
      <div className="glass-panel rounded-xl p-8 text-center">
        <p className="text-on-surface-variant text-body-sm">
          {runs.length === 0
            ? "No MigrationRuns found in the cluster."
            : `No matches for "${searchQuery}".`}
        </p>
      </div>
    );
  }

  return (
    <div className="overflow-x-auto">
      <table className="w-full border-collapse">
        <thead>
          <tr className="bg-surface-container-high/50 border-b border-outline-variant">
            <Th>Migration ID</Th>
            <Th>Status</Th>
            <Th className="w-1/3">Progress matrix</Th>
            <Th align="right">Throughput</Th>
            <Th align="right">Copied</Th>
            <Th align="center">Actions</Th>
          </tr>
        </thead>
        <tbody className="font-code-md text-code-sm">
          {filtered.map((mr) => (
            <RunRow
              key={`${mr.metadata.namespace}/${mr.metadata.name}`}
              run={mr}
              throughput={lookupThroughput(mr.spec.migrationId)}
              bytes={lookupBytes(mr.spec.migrationId)}
              onPauseChange={onPauseChange}
            />
          ))}
        </tbody>
      </table>
    </div>
  );
}

interface RunRowProps {
  run: MigrationRun;
  throughput: number | null;
  bytes: number | null;
  onPauseChange: () => void;
}

function RunRow({ run, throughput, bytes, onPauseChange }: RunRowProps) {
  const [transient, setTransient] = useState<"pausing" | "resuming" | null>(null);
  const [pauseError, setPauseError] = useState<string | null>(null);

  const phase = run.status?.phase;
  const isTerminal = phase === "Succeeded" || phase === "Failed";
  const canPause = !isTerminal;
  const isPaused = phase === "Paused" || run.spec.pause === true;

  const togglePause = async () => {
    setPauseError(null);
    const target = !isPaused;
    setTransient(target ? "pausing" : "resuming");
    try {
      await pauseMigrationRun(run.metadata.namespace, run.metadata.name, target);
      onPauseChange(); // trigger a refresh; SSE will also fire
    } catch (e) {
      setPauseError(e instanceof Error ? e.message : String(e));
      setTransient(null);
    }
    // We deliberately don't clear `transient` on success — wait for
    // the watch event to land with the new phase. The pill flips
    // away from the transient state when `phase` changes.
  };

  // Clear transient state once the underlying phase reflects the toggle.
  useEffect(() => {
    if (transient === "pausing" && phase === "Paused") setTransient(null);
    if (transient === "resuming" && phase !== "Paused") setTransient(null);
  }, [phase, transient]);

  return (
    <tr className="border-b border-outline-variant/30 hover:bg-surface-container-high transition-colors">
      <td className="px-4 py-4">
        <Link
          to={`/runs/${encodeURIComponent(run.metadata.namespace)}/${encodeURIComponent(run.metadata.name)}`}
          className="text-primary font-bold hover:underline"
        >
          {run.spec.migrationId}
        </Link>
        <div className="text-[9px] font-label-caps text-on-surface-variant uppercase mt-0.5">
          {formatRelative(run.metadata.creationTimestamp)}
        </div>
      </td>
      <td className="px-4 py-4">
        <PhasePill phase={phase} transient={transient ?? undefined} />
      </td>
      <td className="px-4 py-4">
        <ProgressBar totals={run.status?.totals} phase={phase} />
      </td>
      <td className="px-4 py-4 text-right">
        {isTerminal ? "—" : formatRate(throughput)}
      </td>
      <td className="px-4 py-4 text-right text-on-surface">
        {formatBytes(bytes ?? 0)}
      </td>
      <td className="px-4 py-4 text-center">
        <div className="flex items-center justify-center gap-2">
          {canPause && (
            <button
              type="button"
              onClick={togglePause}
              disabled={transient !== null}
              title={isPaused ? "Resume" : "Pause"}
              className="p-1 hover:bg-surface-container-highest rounded text-on-surface-variant active:scale-95 transition-all disabled:opacity-50 disabled:cursor-not-allowed"
            >
              <span className="material-symbols-outlined text-[18px]">
                {isPaused ? "play_arrow" : "pause"}
              </span>
            </button>
          )}
          <Link
            to={`/runs/${encodeURIComponent(run.metadata.namespace)}/${encodeURIComponent(run.metadata.name)}`}
            className="p-1 hover:bg-surface-container-highest rounded text-on-surface-variant active:scale-95 transition-all"
            title="Details"
          >
            <span className="material-symbols-outlined text-[18px]">
              chevron_right
            </span>
          </Link>
        </div>
        {pauseError && (
          <div className="text-[9px] font-label-caps text-error uppercase mt-1">
            {pauseError}
          </div>
        )}
      </td>
    </tr>
  );
}

function Th({
  children,
  align = "left",
  className = "",
}: {
  children: React.ReactNode;
  align?: "left" | "right" | "center";
  className?: string;
}) {
  const alignClass =
    align === "right"
      ? "text-right"
      : align === "center"
        ? "text-center"
        : "text-left";
  return (
    <th
      className={`${alignClass} px-4 py-3 font-label-caps text-label-caps text-on-surface-variant uppercase tracking-wider ${className}`}
    >
      {children}
    </th>
  );
}

/*
 * filterRuns implements the search box. Matches against
 * `migration_id` and `metadata.name` substring, case-insensitive.
 * Empty query returns everything.
 */
function filterRuns(runs: MigrationRun[], query: string): MigrationRun[] {
  if (!query.trim()) return runs;
  const q = query.toLowerCase();
  return runs.filter(
    (mr) =>
      mr.spec.migrationId.toLowerCase().includes(q) ||
      mr.metadata.name.toLowerCase().includes(q),
  );
}

/*
 * usePromVector polls Prometheus with one query that returns a
 * vector and exposes a lookup function `(migrationId) → value`.
 *
 * NOTE: today's engine doesn't apply the `migration_id` label to
 * `image_mover_jobs_total` (only `dest_account` and `status` — the
 * top v2 ask in PRD §6.3). Until that lands, this query returns
 * operator-wide aggregate data and we surface the same aggregate
 * for every row via a sentinel fallback. The page header has a
 * one-line note explaining this; rather than render dashes
 * everywhere we render the truthful (if coarse) operator total.
 *
 * The hook returns a closure rather than a Map so the
 * "always return the same aggregate when no per-id label is
 * present" rule lives in one place instead of leaking into each
 * row's render.
 */
function usePromVector(
  query: string,
  labelKey: string,
): (migrationId: string) => number | null {
  const [byId, setById] = useState<Map<string, number>>(new Map());
  const [aggregate, setAggregate] = useState<number | null>(null);

  useEffect(() => {
    let cancelled = false;
    const tick = async () => {
      try {
        const resp = await promQuery(query);
        if (cancelled || resp.status !== "success" || !resp.data) return;
        const next = new Map<string, number>();
        const values = resp.data.result as PromInstantValue[];
        let agg = 0;
        for (const v of values) {
          const id = v.metric[labelKey];
          const val = parseFloat(v.value[1]);
          if (!Number.isFinite(val)) continue;
          agg += val;
          if (id) next.set(id, val);
        }
        setById(next);
        setAggregate(next.size === 0 ? agg : null);
      } catch (e) {
        if (cancelled) return;
        if (e instanceof Error && isPrometheusUnreachable(e)) {
          setById(new Map());
          setAggregate(null);
        }
      }
    };
    tick();
    // Runs-list table refreshes at 10s alongside KpiStrip. SSE
    // already drives the K8s-side fields (phase, totals); the
    // 10s poll only updates the throughput + bytes columns.
    const id = window.setInterval(tick, 10_000);
    return () => {
      cancelled = true;
      window.clearInterval(id);
    };
  }, [query, labelKey]);

  return (migrationId: string) => {
    const v = byId.get(migrationId);
    if (v != null) return v;
    return aggregate;
  };
}
