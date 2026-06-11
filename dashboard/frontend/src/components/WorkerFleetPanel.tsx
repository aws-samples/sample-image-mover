import { useEffect, useState } from "react";
import { getWorkers } from "@/api/client";
import { isNotFound } from "@/api/hooks";
import type { WorkersResponse } from "@/api/types";

/*
 * WorkerFleetPanel — RunDetail page panel that surfaces the K8s Job
 * + worker pods backing a scale-out MigrationRun (PRD
 * docs/04-prd-scale-out.md §6.11).
 *
 * The panel is always rendered. In --execution-mode=in-pod the
 * backend returns executionMode="in-pod" with no Job/pods and the
 * panel renders a small note. The intent is to make execution mode
 * always visible so operators can tell at a glance whether the run
 * was scaled out.
 *
 * Polling cadence: 5s. The pod list churns during a run and a
 * coarser cadence makes the panel feel stale during the scheduling
 * window when Auto Mode provisions fresh nodes.
 */

const POLL_INTERVAL_MS = 5_000;

type LoadState =
  | { kind: "loading" }
  | { kind: "ok"; data: WorkersResponse }
  | { kind: "gone" }
  | { kind: "error"; message: string };

export function WorkerFleetPanel({ ns, name }: { ns: string; name: string }) {
  const [state, setState] = useState<LoadState>({ kind: "loading" });

  useEffect(() => {
    let cancelled = false;
    const tick = async () => {
      try {
        const data = await getWorkers(ns, name);
        if (!cancelled) setState({ kind: "ok", data });
      } catch (e) {
        if (cancelled) return;
        if (e instanceof Error && isNotFound(e)) {
          setState({ kind: "gone" });
        } else {
          setState({
            kind: "error",
            message: e instanceof Error ? e.message : String(e),
          });
        }
      }
    };
    tick();
    const id = window.setInterval(tick, POLL_INTERVAL_MS);
    return () => {
      cancelled = true;
      window.clearInterval(id);
    };
  }, [ns, name]);

  return (
    <section className="glass-panel rounded-xl">
      <div className="px-4 py-3 border-b border-outline-variant bg-surface-container-low">
        <h3 className="font-headline-md text-headline-md">Worker fleet</h3>
        <p className="text-[11px] text-on-surface-variant mt-0.5">
          Per-run K8s Job and worker pods. Anti-affinity on{" "}
          <code className="font-code-sm">kubernetes.io/hostname</code>{" "}
          ensures one worker pod per node (PRD §6.10).
        </p>
      </div>
      {renderBody(state)}
    </section>
  );
}

function renderBody(state: LoadState) {
  if (state.kind === "loading") {
    return (
      <p className="px-4 py-6 text-on-surface-variant text-body-sm">
        Loading workers…
      </p>
    );
  }
  if (state.kind === "gone") {
    return (
      <p className="px-4 py-6 text-on-surface-variant text-body-sm">
        This MigrationRun no longer exists — it was deleted. Return to the
        runs list to pick a current run.
      </p>
    );
  }
  if (state.kind === "error") {
    return (
      <p className="px-4 py-6 text-error text-body-sm">{state.message}</p>
    );
  }

  const { executionMode, job, pods } = state.data;

  if (executionMode === "scaleout-skipped") {
    // The reconciler short-circuited Job creation because every
    // planned job was already terminal-Succeeded in DDB from a
    // prior run. No workers were ever spawned. PRD
    // docs/04-prd-scale-out.md §6.6 resumability story.
    return (
      <div className="px-4 py-4 border-l-4 border-l-secondary bg-secondary-container/20 text-body-sm">
        <p className="font-bold mb-1">No workers needed.</p>
        <p className="text-on-surface-variant">
          Every job in this run's plan was already migrated by an
          earlier run. The reconciler short-circuited Job creation —
          no worker pods were spawned, no DDB write churn, no
          scheduling cost. Totals reflect the resumability fast path
          (skipped = planned).
        </p>
      </div>
    );
  }

  if (executionMode === "in-pod") {
    // Scale-out is the default execution mode; an in-pod run is
    // either a legacy run (created before the v0.2 chart roll-out)
    // or evidence of a misconfig (operator not actually running with
    // --execution-mode=scaleout). The pre-flight tile on the home
    // page should catch the latter; this banner is a per-run hint.
    return (
      <div className="px-4 py-4 border-l-4 border-l-tertiary bg-tertiary-container/20 text-body-sm">
        <p className="font-bold mb-1">No worker fleet for this run.</p>
        <p className="text-on-surface-variant">
          The operator reconciled this run in-process instead of
          creating a worker Job. Either it predates the scale-out
          rollout, or the operator is running with{" "}
          <code className="font-code-sm">--execution-mode=in-pod</code>.
          See the pre-flight tile on the runs page for cluster-wide
          status.
        </p>
      </div>
    );
  }

  return (
    <div className="px-4 py-3 space-y-4">
      {job && <JobSummary job={job} />}
      <PodTable pods={pods} />
    </div>
  );
}

function JobSummary({ job }: { job: NonNullable<WorkersResponse["job"]> }) {
  const completed = job.completions > 0
    ? Math.round((job.succeeded / job.completions) * 100)
    : 0;
  return (
    <div className="grid grid-cols-2 md:grid-cols-5 gap-3 text-body-sm">
      <Stat label="Job" value={job.name} mono />
      <Stat
        label="Parallelism / completions"
        value={`${job.parallelism} / ${job.completions}`}
      />
      <Stat
        label="Active"
        value={String(job.active)}
        accent="primary"
      />
      <Stat
        label="Succeeded"
        value={`${job.succeeded} (${completed}%)`}
        accent="secondary"
      />
      <Stat
        label="Failed"
        value={String(job.failed)}
        accent={job.failed > 0 ? "error" : undefined}
      />
    </div>
  );
}

function Stat({
  label,
  value,
  mono,
  accent,
}: {
  label: string;
  value: string;
  mono?: boolean;
  accent?: "primary" | "secondary" | "error";
}) {
  const accentClass =
    accent === "primary"
      ? "text-primary font-bold"
      : accent === "secondary"
      ? "text-secondary"
      : accent === "error"
      ? "text-error font-bold"
      : "";
  return (
    <div>
      <div className="text-label-caps text-label-caps text-on-surface-variant uppercase tracking-wider">
        {label}
      </div>
      <div
        className={`mt-0.5 ${accentClass} ${mono ? "font-code-md text-code-sm break-all" : ""}`}
      >
        {value}
      </div>
    </div>
  );
}

function PodTable({ pods }: { pods: WorkersResponse["pods"] }) {
  if (pods.length === 0) {
    return (
      <p className="text-on-surface-variant text-body-sm">
        No worker pods scheduled yet.
      </p>
    );
  }
  // Sort: Running first (most relevant), then by name.
  const sorted = [...pods].sort((a, b) => {
    const ra = phaseRank(a.phase);
    const rb = phaseRank(b.phase);
    if (ra !== rb) return ra - rb;
    return a.name.localeCompare(b.name);
  });
  return (
    <div className="overflow-x-auto">
      <table className="w-full">
        <thead>
          <tr className="bg-surface-container-high/50 border-b border-outline-variant">
            <Th>Pod</Th>
            <Th>Node</Th>
            <Th>Phase</Th>
            <Th>Started</Th>
          </tr>
        </thead>
        <tbody className="font-code-md text-code-sm">
          {sorted.map((p) => (
            <tr
              key={p.name}
              className="border-b border-outline-variant/30 hover:bg-surface-container-high transition-colors"
            >
              <td className="px-4 py-2 text-primary break-all">{p.name}</td>
              <td className="px-4 py-2 text-on-surface-variant break-all">
                {p.node || "—"}
              </td>
              <td className="px-4 py-2">
                <PhaseBadge phase={p.phase} />
              </td>
              <td className="px-4 py-2 text-on-surface-variant">
                {formatRelative(p.startTime)}
              </td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

function Th({ children }: { children: React.ReactNode }) {
  return (
    <th className="text-left px-4 py-2 font-label-caps text-label-caps text-on-surface-variant uppercase tracking-wider">
      {children}
    </th>
  );
}

function phaseRank(phase: string): number {
  switch (phase) {
    case "Running":
      return 0;
    case "Pending":
      return 1;
    case "Succeeded":
      return 2;
    case "Failed":
      return 3;
    default:
      return 4;
  }
}

function PhaseBadge({ phase }: { phase: string }) {
  const cls =
    phase === "Running"
      ? "bg-primary-container text-on-primary-container"
      : phase === "Succeeded"
      ? "bg-secondary-container text-on-secondary-container"
      : phase === "Failed"
      ? "bg-error-container text-on-error-container font-bold"
      : "bg-surface-container-high text-on-surface-variant";
  return (
    <span
      className={`inline-block px-2 py-0.5 rounded-full text-label-sm font-label-md ${cls}`}
    >
      {phase}
    </span>
  );
}

function formatRelative(iso: string | undefined): string {
  if (!iso) return "—";
  const d = new Date(iso).getTime();
  if (!Number.isFinite(d)) return "—";
  const seconds = Math.max(0, Math.round((Date.now() - d) / 1000));
  if (seconds < 60) return `${seconds}s ago`;
  const minutes = Math.round(seconds / 60);
  if (minutes < 60) return `${minutes}m ago`;
  const hours = Math.round(minutes / 60);
  return `${hours}h ago`;
}
