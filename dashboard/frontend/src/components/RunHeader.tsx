import { useEffect, useState } from "react";
import { pauseMigrationRun } from "@/api/client";
import type { DashboardConfig, MigrationRun } from "@/api/types";
import { formatRelative } from "@/lib/format";
import { consoleUrl, parseS3Url } from "@/lib/s3";
import { PhasePill } from "./PhasePill";

interface Props {
  run: MigrationRun;
  config: DashboardConfig | null;
  onChange: () => void;
}

/*
 * RunHeader — the strip at the top of the run detail page (PRD §6.3
 * "Header strip").
 *
 * Renders identity (migration_id, namespace, age), the phase pill,
 * the pause/unpause control, and the AWS S3 console deep-link
 * constructed client-side from the operator's raw `s3://...` URL.
 *
 * The dashboard backend never reads the artifact; this is purely
 * link transformation. When the operator's region is unknown
 * (chart `summary.region` not set), we still render the link via
 * the region-less S3 console host, which auto-redirects.
 */
export function RunHeader({ run, config, onChange }: Props) {
  const [transient, setTransient] = useState<"pausing" | "resuming" | null>(
    null,
  );
  const [pauseError, setPauseError] = useState<string | null>(null);

  const phase = run.status?.phase;
  const isTerminal = phase === "Succeeded" || phase === "Failed";
  const isPaused = phase === "Paused" || run.spec.pause === true;

  useEffect(() => {
    if (transient === "pausing" && phase === "Paused") setTransient(null);
    if (transient === "resuming" && phase !== "Paused") setTransient(null);
  }, [phase, transient]);

  const togglePause = async () => {
    setPauseError(null);
    const target = !isPaused;
    setTransient(target ? "pausing" : "resuming");
    try {
      await pauseMigrationRun(
        run.metadata.namespace,
        run.metadata.name,
        target,
      );
      onChange();
    } catch (e) {
      setPauseError(e instanceof Error ? e.message : String(e));
      setTransient(null);
    }
  };

  const startedAt = run.status?.startedAt ?? run.metadata.creationTimestamp;
  const duration = computeDuration(
    run.status?.startedAt,
    run.status?.completedAt,
  );

  const s3 = parseS3Url(run.status?.summaryArtifactURL);
  const region = config?.summaryRegion ?? "";
  const s3Link = s3 ? consoleUrl(s3, region) : null;

  return (
    <header className="glass-panel rounded-xl p-4 space-y-3">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div>
          <p className="font-label-caps text-label-caps text-on-surface-variant uppercase tracking-widest">
            {run.metadata.namespace} · {run.metadata.name}
          </p>
          <h2 className="font-headline-lg text-headline-lg text-primary">
            {run.spec.migrationId}
          </h2>
          <div className="flex flex-wrap items-center gap-3 mt-2 text-body-sm text-on-surface-variant">
            <PhasePill phase={phase} transient={transient ?? undefined} />
            <span>
              Started{" "}
              <span
                className="text-on-surface"
                title={startedAt ?? undefined}
              >
                {formatRelative(startedAt)}
              </span>
            </span>
            {run.status?.completedAt && (
              <span>
                Completed{" "}
                <span
                  className="text-on-surface"
                  title={run.status.completedAt}
                >
                  {formatRelative(run.status.completedAt)}
                </span>
              </span>
            )}
            {duration && (
              <span>
                Duration <span className="text-on-surface">{duration}</span>
              </span>
            )}
          </div>
        </div>
        <div className="flex items-center gap-2">
          {!isTerminal && (
            <button
              type="button"
              onClick={togglePause}
              disabled={transient !== null}
              className="inline-flex items-center gap-1.5 px-3 py-2 rounded border border-outline-variant text-on-surface bg-surface-container-high hover:bg-surface-container-highest active:scale-[0.98] transition-all disabled:opacity-50 disabled:cursor-not-allowed"
            >
              <span className="material-symbols-outlined text-[18px]">
                {isPaused ? "play_arrow" : "pause"}
              </span>
              <span className="font-label-caps text-label-caps uppercase">
                {isPaused ? "Resume" : "Pause"}
              </span>
            </button>
          )}
          {s3Link && (
            <a
              href={s3Link}
              target="_blank"
              rel="noreferrer noopener"
              className="inline-flex items-center gap-1.5 px-3 py-2 rounded bg-primary text-on-primary font-bold hover:bg-primary-fixed-dim active:scale-[0.98] transition-all"
              title={run.status?.summaryArtifactURL ?? ""}
            >
              <span className="material-symbols-outlined text-[18px]">
                open_in_new
              </span>
              <span className="font-label-caps text-label-caps uppercase">
                Open in S3 console
              </span>
            </a>
          )}
          {s3 && (
            <button
              type="button"
              onClick={() =>
                navigator.clipboard?.writeText(
                  run.status?.summaryArtifactURL ?? "",
                )
              }
              className="p-1 hover:bg-surface-container-highest rounded text-on-surface-variant active:scale-95 transition-all"
              title="Copy s3:// URL"
            >
              <span className="material-symbols-outlined text-[18px]">
                content_copy
              </span>
            </button>
          )}
        </div>
      </div>
      {pauseError && (
        <p className="text-body-sm text-error">{pauseError}</p>
      )}
    </header>
  );
}

function computeDuration(
  startedAt: string | undefined,
  completedAt: string | undefined,
): string | null {
  if (!startedAt) return null;
  const start = new Date(startedAt).getTime();
  if (!Number.isFinite(start)) return null;
  const end = completedAt ? new Date(completedAt).getTime() : Date.now();
  if (!Number.isFinite(end) || end < start) return null;
  const seconds = Math.round((end - start) / 1000);
  if (seconds < 60) return `${seconds}s`;
  const minutes = Math.floor(seconds / 60);
  const remSec = seconds % 60;
  if (minutes < 60) return remSec > 0 ? `${minutes}m ${remSec}s` : `${minutes}m`;
  const hours = Math.floor(minutes / 60);
  const remMin = minutes % 60;
  return remMin > 0 ? `${hours}h ${remMin}m` : `${hours}h`;
}
