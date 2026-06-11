import { useEffect, useMemo, useState } from "react";
import { getJobs } from "@/api/client";
import { isNotFound } from "@/api/hooks";
import type {
  JobCounts,
  JobRow,
  JobStatus,
  JobsResponse,
} from "@/api/types";

/*
 * JobHeatmap — RunDetail page panel that visualizes per-job state
 * for a MigrationRun. PRD docs/04-prd-scale-out.md §6.11.
 *
 * The grid contains one cell per planned job, colored by current
 * state in DynamoDB. Refreshes every 5s while the page is open.
 *
 * Use cases:
 *   - Identify stragglers ("most pods are green; one row is still
 *     amber after 10 minutes").
 *   - Watch work-stealing happen during early scale-out runs (cells
 *     flipping in waves as workers claim and complete).
 *   - Spot localized failures (a band of red in a single repo).
 *
 * Caveats:
 *   - Cell density grows linearly with planned count. A 50,000-job
 *     run renders 50,000 cells. We use plain CSS grid with
 *     fixed-size cells and let the browser virtualize via overflow
 *     scrolling; tested to ~5k cells without lag, larger runs may
 *     get a top-N filter in v2.
 *   - The data path goes dashboard → operator HTTP → DynamoDB
 *     BatchGetItem. The operator's --jobs-api-bind-address must be
 *     wired and the dashboard's --jobs-api-url must point at it
 *     (see chart values).
 */

const POLL_INTERVAL_MS = 5_000;

// Max cells rendered before we degrade to "show counts only".
// Stops the page from melting on multi-thousand-job runs.
const CELL_RENDER_CAP = 5_000;

type LoadState =
  | { kind: "loading" }
  | { kind: "ok"; data: JobsResponse }
  | { kind: "unavailable" }
  | { kind: "gone" }
  | { kind: "error"; message: string };

interface Props {
  ns: string;
  name: string;
  /** When false, the panel renders a placeholder explaining the
   *  --jobs-api-url flag is unset on the dashboard. */
  configured: boolean;
}

export function JobHeatmap({ ns, name, configured }: Props) {
  const [state, setState] = useState<LoadState>({ kind: "loading" });
  const [selected, setSelected] = useState<JobRow | null>(null);

  useEffect(() => {
    if (!configured) {
      setState({ kind: "unavailable" });
      return;
    }
    let cancelled = false;
    const tick = async () => {
      try {
        const data = await getJobs(ns, name);
        if (!cancelled) setState({ kind: "ok", data });
      } catch (e) {
        if (cancelled) return;
        // 503 from the backend = jobs API unconfigured. Treat as
        // unavailable rather than error so the wording stays calm.
        // 404 = the CR was deleted out from under the open page.
        const msg = e instanceof Error ? e.message : String(e);
        if (msg.includes("503")) {
          setState({ kind: "unavailable" });
        } else if (e instanceof Error && isNotFound(e)) {
          setState({ kind: "gone" });
        } else {
          setState({ kind: "error", message: msg });
        }
      }
    };
    tick();
    const id = window.setInterval(tick, POLL_INTERVAL_MS);
    return () => {
      cancelled = true;
      window.clearInterval(id);
    };
  }, [ns, name, configured]);

  return (
    <section className="glass-panel rounded-xl">
      <div className="px-4 py-3 border-b border-outline-variant bg-surface-container-low">
        <h3 className="font-headline-md text-headline-md">Job state</h3>
        <p className="text-[11px] text-on-surface-variant mt-0.5">
          One cell per planned job, colored by current DynamoDB state.
          Hover for details; click to pin.
        </p>
      </div>
      {renderBody(state, selected, setSelected)}
    </section>
  );
}

function renderBody(
  state: LoadState,
  selected: JobRow | null,
  setSelected: (j: JobRow | null) => void,
) {
  if (state.kind === "loading") {
    return (
      <p className="px-4 py-6 text-on-surface-variant text-body-sm">
        Loading job state…
      </p>
    );
  }
  if (state.kind === "unavailable") {
    return (
      <div className="px-4 py-4 border-l-4 border-l-tertiary bg-tertiary-container/20 text-body-sm">
        <p className="font-bold mb-1">Heatmap unavailable.</p>
        <p className="text-on-surface-variant">
          Set{" "}
          <code className="font-code-sm">jobsAPI.url</code> on the
          dashboard chart and ensure the operator chart's{" "}
          <code className="font-code-sm">controller.jobsAPI</code> is
          enabled. PRD §6.11.
        </p>
      </div>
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

  const { counts, jobs } = state.data;
  return (
    <div className="px-4 py-3 space-y-3">
      <CountsLegend counts={counts} />
      <Heatmap jobs={jobs} onSelect={setSelected} selectedID={selected?.id ?? null} />
      {selected && <SelectedDetail row={selected} />}
    </div>
  );
}

function CountsLegend({ counts }: { counts: JobCounts }) {
  const items: Array<{ status: JobStatus; n: number }> = [
    { status: "Pending", n: counts.pending },
    { status: "InProgress", n: counts.inProgress },
    { status: "Succeeded", n: counts.succeeded },
    { status: "Skipped", n: counts.skipped },
    { status: "Failed", n: counts.failed },
  ];
  return (
    <div className="flex items-center gap-3 flex-wrap text-body-sm">
      <span className="text-on-surface-variant">
        {counts.planned} planned
      </span>
      {items.map((it) => (
        <span key={it.status} className="inline-flex items-center gap-1.5">
          <span className={`w-3 h-3 rounded-sm ${cellColorClass(it.status)}`} />
          <span
            className={
              it.status === "Failed" && it.n > 0
                ? "text-error font-bold"
                : "text-on-surface-variant"
            }
          >
            {it.status}: {it.n}
          </span>
        </span>
      ))}
    </div>
  );
}

function Heatmap({
  jobs,
  selectedID,
  onSelect,
}: {
  jobs: JobRow[];
  selectedID: string | null;
  onSelect: (j: JobRow | null) => void;
}) {
  const tooMany = jobs.length > CELL_RENDER_CAP;
  // Sorted view so failures float to the top; users almost always
  // care about red cells first. Ties broken by status order then ID
  // so the layout is deterministic between polls.
  const sorted = useMemo(() => {
    if (tooMany) return jobs;
    const copy = [...jobs];
    copy.sort((a, b) => {
      const sa = sortRank(a.status);
      const sb = sortRank(b.status);
      if (sa !== sb) return sa - sb;
      return a.id.localeCompare(b.id);
    });
    return copy;
  }, [jobs, tooMany]);

  if (tooMany) {
    return (
      <div className="text-body-sm text-on-surface-variant">
        Too many jobs ({jobs.length.toLocaleString()}) to render
        individually. Showing summary counts only — drill-in arrives
        in v2 with a top-N filter.
      </div>
    );
  }

  return (
    <div
      className="grid gap-[2px] max-h-[320px] overflow-y-auto pr-1"
      style={{ gridTemplateColumns: "repeat(auto-fill, minmax(14px, 1fr))" }}
    >
      {sorted.map((j) => (
        <button
          key={j.id}
          type="button"
          aria-label={`${j.source} → ${j.dest}: ${j.status}`}
          title={`${j.source} → ${j.dest}\n${j.status}${
            j.error ? "\n" + j.error : ""
          }`}
          onClick={() => onSelect(selectedID === j.id ? null : j)}
          className={`h-[14px] rounded-sm transition-transform ${cellColorClass(
            j.status,
          )} ${selectedID === j.id ? "ring-2 ring-primary scale-110" : "hover:scale-110"}`}
        />
      ))}
    </div>
  );
}

function SelectedDetail({ row }: { row: JobRow }) {
  return (
    <div className="border-t border-outline-variant pt-3 text-body-sm space-y-1">
      <div>
        <span className="text-on-surface-variant">Source: </span>
        <code className="font-code-sm">{row.source}</code>
      </div>
      <div>
        <span className="text-on-surface-variant">Dest: </span>
        <code className="font-code-sm">{row.dest}</code>
      </div>
      <div>
        <span className="text-on-surface-variant">Status: </span>
        <span
          className={`font-bold ${
            row.status === "Failed"
              ? "text-error"
              : row.status === "Succeeded"
              ? "text-secondary"
              : ""
          }`}
        >
          {row.status}
        </span>
        {row.attemptNum && row.attemptNum > 0 && (
          <span className="text-on-surface-variant ml-2">
            (attempt {row.attemptNum})
          </span>
        )}
      </div>
      {row.error && (
        <div>
          <span className="text-on-surface-variant">Error: </span>
          <span className="text-error font-code-sm break-words">
            {row.error}
          </span>
        </div>
      )}
    </div>
  );
}

function cellColorClass(status: JobStatus): string {
  switch (status) {
    case "Failed":
      return "bg-error";
    case "Succeeded":
      return "bg-secondary";
    case "Skipped":
      return "bg-secondary/40";
    case "InProgress":
      return "bg-primary animate-pulse";
    default:
      return "bg-surface-container-high";
  }
}

function sortRank(status: JobStatus): number {
  switch (status) {
    case "Failed":
      return 0;
    case "InProgress":
      return 1;
    case "Pending":
      return 2;
    case "Succeeded":
      return 3;
    case "Skipped":
      return 4;
  }
}
