import { useEffect, useState } from "react";
import { getPreflight } from "@/api/client";
import type {
  PreflightCheck,
  PreflightResponse,
  PreflightStatus,
} from "@/api/types";

/*
 * PreflightTile — runs-page tile that surfaces scale-out
 * misconfiguration before a MigrationRun is created.
 *
 * Three checks today (run by the backend's /api/preflight handler):
 *
 *   - operator-args:    scale-out flags wired correctly
 *   - pushgateway:      reachable from the dashboard pod
 *   - schedulable-nodes: enough capacity for --workers (informational
 *                       on Auto Mode clusters; Karpenter scales up)
 *
 * Polls every 30s. The whole tile collapses into a single-line
 * "All scale-out prerequisites met" pill when every check is OK; an
 * expanded list only appears when at least one check is non-OK so
 * the happy path doesn't take up vertical space on every page load.
 */

const POLL_INTERVAL_MS = 30_000;

type LoadState =
  | { kind: "loading" }
  | { kind: "ok"; data: PreflightResponse }
  | { kind: "error"; message: string };

export function PreflightTile() {
  const [state, setState] = useState<LoadState>({ kind: "loading" });
  const [expanded, setExpanded] = useState(false);

  useEffect(() => {
    let cancelled = false;
    const tick = async () => {
      try {
        const data = await getPreflight();
        if (!cancelled) setState({ kind: "ok", data });
      } catch (e) {
        if (cancelled) return;
        setState({
          kind: "error",
          message: e instanceof Error ? e.message : String(e),
        });
      }
    };
    tick();
    const id = window.setInterval(tick, POLL_INTERVAL_MS);
    return () => {
      cancelled = true;
      window.clearInterval(id);
    };
  }, []);

  if (state.kind === "loading") {
    return (
      <section className="glass-panel rounded-xl px-4 py-3 text-body-sm text-on-surface-variant">
        Running pre-flight…
      </section>
    );
  }
  if (state.kind === "error") {
    return (
      <section className="glass-panel rounded-xl px-4 py-3 text-body-sm text-error">
        Pre-flight check failed: {state.message}
      </section>
    );
  }

  const { checks } = state.data;
  const summary = summarize(checks);
  const allGreen = summary.fail === 0 && summary.warn === 0;

  return (
    <section className="glass-panel rounded-xl">
      <button
        type="button"
        className="w-full text-left px-4 py-3 flex items-center justify-between hover:bg-surface-container-high transition-colors"
        onClick={() => setExpanded((v) => !v)}
        aria-expanded={expanded}
      >
        <div className="flex items-center gap-3">
          <SummaryIcon status={summary.worst} />
          <div>
            <div className="font-headline-md text-headline-md">
              {summaryHeadline(summary)}
            </div>
            <div className="text-[11px] text-on-surface-variant">
              {summarySubline(summary, checks)}
            </div>
          </div>
        </div>
        <span
          className={`material-symbols-outlined text-[18px] text-on-surface-variant transition-transform ${
            expanded ? "rotate-180" : ""
          }`}
        >
          expand_more
        </span>
      </button>
      {(expanded || !allGreen) && (
        <ul className="border-t border-outline-variant divide-y divide-outline-variant/30">
          {checks.map((c) => (
            <li
              key={c.name}
              className="px-4 py-3 flex items-start gap-3 text-body-sm"
            >
              <StatusPill status={c.status} />
              <div className="flex-1 min-w-0">
                <div className="font-bold">{c.title}</div>
                <div className="text-on-surface-variant break-words">
                  {c.detail}
                </div>
              </div>
            </li>
          ))}
        </ul>
      )}
    </section>
  );
}

function summarize(checks: PreflightCheck[]) {
  let ok = 0,
    warn = 0,
    fail = 0,
    skipped = 0;
  for (const c of checks) {
    switch (c.status) {
      case "ok":
        ok++;
        break;
      case "warn":
        warn++;
        break;
      case "fail":
        fail++;
        break;
      case "skipped":
        skipped++;
        break;
    }
  }
  let worst: PreflightStatus = "ok";
  if (fail > 0) worst = "fail";
  else if (warn > 0) worst = "warn";
  else if (skipped === checks.length) worst = "skipped";
  return { ok, warn, fail, skipped, worst };
}

function summaryHeadline(summary: ReturnType<typeof summarize>): string {
  if (summary.fail > 0)
    return `Pre-flight: ${summary.fail} failure${summary.fail === 1 ? "" : "s"}`;
  if (summary.warn > 0)
    return `Pre-flight: ${summary.warn} warning${summary.warn === 1 ? "" : "s"}`;
  return "Pre-flight: scale-out ready";
}

function summarySubline(
  summary: ReturnType<typeof summarize>,
  checks: PreflightCheck[],
): string {
  const passing = checks.length - summary.fail - summary.warn - summary.skipped;
  return `${passing}/${checks.length} checks passing${
    summary.skipped > 0 ? `; ${summary.skipped} skipped` : ""
  }`;
}

function SummaryIcon({ status }: { status: PreflightStatus }) {
  const cls =
    status === "fail"
      ? "bg-error-container text-on-error-container"
      : status === "warn"
      ? "bg-tertiary-container text-on-tertiary-container"
      : status === "skipped"
      ? "bg-surface-container-high text-on-surface-variant"
      : "bg-secondary-container text-on-secondary-container";
  const icon =
    status === "fail"
      ? "error"
      : status === "warn"
      ? "warning"
      : status === "skipped"
      ? "help"
      : "check_circle";
  return (
    <span
      className={`inline-flex items-center justify-center w-8 h-8 rounded-full ${cls}`}
    >
      <span className="material-symbols-outlined text-[20px]">{icon}</span>
    </span>
  );
}

function StatusPill({ status }: { status: PreflightStatus }) {
  const cls =
    status === "fail"
      ? "bg-error-container text-on-error-container font-bold"
      : status === "warn"
      ? "bg-tertiary-container text-on-tertiary-container"
      : status === "skipped"
      ? "bg-surface-container-high text-on-surface-variant"
      : "bg-secondary-container text-on-secondary-container";
  return (
    <span
      className={`inline-block px-2 py-0.5 rounded-full text-label-sm font-label-md uppercase tracking-wider min-w-[60px] text-center ${cls}`}
    >
      {status}
    </span>
  );
}
