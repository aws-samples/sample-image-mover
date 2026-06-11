import type { DashboardConfig, MigrationRun } from "@/api/types";
import { consoleFolderUrl, consoleUrl, parseS3Url } from "@/lib/s3";

interface Props {
  run: MigrationRun;
  config: DashboardConfig | null;
}

/*
 * FailedJobsPanel — phase-aware pointer panel (PRD §6.3 "Failed
 * jobs panel").
 *
 * v1 does not render per-job rows. The artifact is one click away
 * via the AWS S3 console deep-link; the dashboard pod has no S3
 * IAM. See PRD §11.3 for rationale.
 *
 * Behavior:
 *   - run still active (non-terminal):
 *       failed > 0 → show conditions hint + a one-line pointer to
 *       operator logs filterable by migration_id.
 *       failed == 0 → render nothing.
 *   - terminal run with summaryArtifactURL:
 *       prominent "Open failed jobs in S3 console" link to the
 *       run's prefix in S3, plus a one-line "what you'll find there".
 *   - terminal run without summaryArtifactURL:
 *       say so with a banner; not all clusters configure S3.
 */
export function FailedJobsPanel({ run, config }: Props) {
  const phase = run.status?.phase;
  const isTerminal = phase === "Succeeded" || phase === "Failed";
  const failed = run.status?.totals?.failed ?? 0;

  if (!isTerminal) {
    if (failed === 0) return null;
    return (
      <Panel title="Failed jobs">
        <p className="text-body-sm text-on-surface">
          {failed} job{failed === 1 ? "" : "s"} have failed so far in this
          run. Per-job detail will be available in the summary artifact when
          this run reaches a terminal phase. Until then, see operator logs:
        </p>
        <pre className="bg-surface-container-low border border-outline-variant rounded p-3 mt-2 font-code-sm text-code-sm overflow-x-auto whitespace-pre">
          kubectl -n image-mover logs deploy/image-mover-operator |{" "}
          {`grep '"migration_id":"${run.spec.migrationId}"'`}
        </pre>
      </Panel>
    );
  }

  // Terminal phase from here.
  const s3 = parseS3Url(run.status?.summaryArtifactURL);
  const region = config?.summaryRegion ?? "";
  if (!s3) {
    return (
      <Panel title="Failed jobs">
        <p className="text-body-sm text-on-surface-variant">
          No S3 summary artifact recorded for this run (operator's{" "}
          <code className="font-code-sm">summaryArtifactURL</code> is unset).
          Per-job detail isn't accessible from the dashboard.
        </p>
      </Panel>
    );
  }

  return (
    <Panel title="Failed jobs">
      <p className="text-body-sm text-on-surface">
        Per-job detail lives in the run's S3 artifact. The CSV has one row
        per job with{" "}
        <code className="font-code-sm">
          source_ref, dest_ref, dest_account, status, attempt_num, error
        </code>
        . Operators with AWS console access can filter and group there.
      </p>
      <div className="flex flex-wrap gap-2 mt-3">
        <a
          href={consoleUrl(s3, region)}
          target="_blank"
          rel="noreferrer noopener"
          className="inline-flex items-center gap-1.5 px-3 py-2 rounded bg-primary text-on-primary font-bold hover:bg-primary-fixed-dim active:scale-[0.98] transition-all"
        >
          <span className="material-symbols-outlined text-[18px]">
            open_in_new
          </span>
          <span className="font-label-caps text-label-caps uppercase">
            Open summary.json
          </span>
        </a>
        <a
          href={consoleFolderUrl(s3, region)}
          target="_blank"
          rel="noreferrer noopener"
          className="inline-flex items-center gap-1.5 px-3 py-2 rounded border border-outline-variant text-on-surface bg-surface-container-high hover:bg-surface-container-highest active:scale-[0.98] transition-all"
        >
          <span className="material-symbols-outlined text-[18px]">folder_open</span>
          <span className="font-label-caps text-label-caps uppercase">
            Browse run folder
          </span>
        </a>
      </div>
      {failed === 0 && (
        <p className="text-body-sm text-on-surface-variant mt-3">
          (No failures in this run — the artifact still has the full per-job
          grid for audit.)
        </p>
      )}
    </Panel>
  );
}

function Panel({
  title,
  children,
}: {
  title: string;
  children: React.ReactNode;
}) {
  return (
    <section className="glass-panel rounded-xl p-4">
      <h3 className="font-headline-md text-headline-md mb-3">{title}</h3>
      {children}
    </section>
  );
}
