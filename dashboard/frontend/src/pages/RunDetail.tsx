import { useEffect } from "react";
import { useParams } from "react-router-dom";
import { getConfig, getMigrationRun } from "@/api/client";
import { useFetch } from "@/api/hooks";
import { isTerminalPhase } from "@/api/types";
import { Banner } from "@/components/Banner";
import { ChartsPanel } from "@/components/ChartsPanel";
import { Conditions } from "@/components/Conditions";
import { FailedJobsPanel } from "@/components/FailedJobsPanel";
import { PerAccountTable } from "@/components/PerAccountTable";
import { ReferrersPanel } from "@/components/ReferrersPanel";
import { RunHeader } from "@/components/RunHeader";
import { SpecSummary } from "@/components/SpecSummary";
import { JobHeatmap } from "@/components/JobHeatmap";
import { WorkerFleetPanel } from "@/components/WorkerFleetPanel";
import { WorkerThroughputPanel } from "@/components/WorkerThroughputPanel";

/*
 * RunDetail — single-CR drill-down page (PRD §6.3).
 *
 * Layout proceeds top-to-bottom:
 *   1. Header strip (identity, phase pill, pause toggle, S3 link)
 *   2. Conditions block — visual anchor on Failed runs
 *   3. Spec summary (with collapsible routes YAML)
 *   4. Per-destination-account table — the centerpiece
 *   5. Referrers panel
 *   6. Charts panel (jobs/sec, latency, throttle vs rate-limited)
 *   7. Failed jobs pointer panel
 *
 * Per-run data sourcing is honest: K8s API for the CR, Prometheus
 * for the operator-wide metrics. The PRD §6.3 note about per-run
 * scoping requiring an engine change is restated as a banner.
 */
export function RunDetail() {
  const { ns, name } = useParams<{ ns: string; name: string }>();
  const { data: config } = useFetch(() => getConfig(), []);
  const {
    data: run,
    error,
    loading,
    refresh,
  } = useFetch(() => getMigrationRun(ns!, name!), [ns, name]);

  // A run is "live" until it reaches a terminal phase. We re-fetch the
  // CR every 10s while live so the page (and the metrics panels below,
  // which key their polling off this flag) notice the moment the run
  // finishes. Once terminal we stop — the CR won't change again and
  // the metrics are frozen.
  const live = !isTerminalPhase(run?.status?.phase);
  useEffect(() => {
    if (!live) return;
    const id = window.setInterval(refresh, 10_000);
    return () => window.clearInterval(id);
    // refresh is stable (useFetch); re-arm whenever liveness flips.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [live]);

  // Only show the full-page loading state on the FIRST load (no run
  // yet). useFetch flips `loading` true on every background refresh
  // too — and we re-fetch the CR every 10s while live — so gating the
  // whole page on `loading` made it blank to "Loading…" and remount
  // every panel each cycle. That was the 10s flicker AND why the
  // charts never settled (they reset mid-fetch). Once we have a run,
  // keep rendering it through subsequent refreshes.
  if (loading && !run) {
    return <p className="text-on-surface-variant">Loading…</p>;
  }
  if (error && !run) {
    return <Banner variant="error">{error.message}</Banner>;
  }
  if (!run) return null;

  return (
    <div className="space-y-4">
      <RunHeader run={run} config={config} onChange={refresh} />
      <Conditions conditions={run.status?.conditions} />
      <SpecSummary run={run} />
      <WorkerFleetPanel ns={ns!} name={name!} />
      <JobHeatmap
        ns={ns!}
        name={name!}
        configured={config?.jobsAPIConfigured ?? false}
      />
      <WorkerThroughputPanel
        migrationID={run.spec?.migrationId ?? ""}
        live={live}
        startedAt={run.status?.startedAt}
        completedAt={run.status?.completedAt}
      />
      <PerAccountTable migrationID={run.spec?.migrationId ?? ""} live={live} />
      <ReferrersPanel live={live} />
      <ChartsPanel
        migrationID={run.spec?.migrationId ?? ""}
        live={live}
        startedAt={run.status?.startedAt}
        completedAt={run.status?.completedAt}
      />
      <FailedJobsPanel run={run} config={config} />
    </div>
  );
}
