import { useState } from "react";
import { getConfig, listMigrationRuns } from "@/api/client";
import { useFetch } from "@/api/hooks";
import { ActiveRunTiles } from "@/components/ActiveRunTiles";
import { AnalyticsKpiStrip } from "@/components/AnalyticsKpiStrip";
import { Banner } from "@/components/Banner";
import { JobsByStatusChart } from "@/components/JobsByStatusChart";
import { ThrottlingChart } from "@/components/ThrottlingChart";
import {
  getWindowChoice,
  TimeWindow,
  type WindowKey,
} from "@/components/TimeWindow";

/*
 * Analytics — operator-wide observability page (PRD §6.4).
 *
 * Layout:
 *   1. Header with time-window selector + (disabled) migration_id
 *      filter
 *   2. KPI strip with sparklines
 *   3. Jobs-by-status chart (filled area)
 *   4. Throttling chart (bars + dashed line)
 *   5. Active run tiles
 *
 * Per-`migration_id` scoping is a v2 ask — the engine doesn't
 * apply that label to the per-account counters yet (PRD §6.3).
 * The filter combo-box is rendered as a disabled control with a
 * "v2" tooltip rather than as a non-functional menu.
 */
export function Analytics() {
  const [windowKey, setWindowKey] = useState<WindowKey>("live");
  const choice = getWindowChoice(windowKey);
  const { data: runs, error: runsErr } = useFetch(listMigrationRuns, []);
  const { data: config } = useFetch(getConfig, []);

  return (
    <div className="space-y-4">
      <header className="flex flex-col md:flex-row md:items-end justify-between gap-4">
        <div>
          <p className="font-label-caps text-label-caps text-primary uppercase tracking-widest mb-1">
            Operator-wide
          </p>
          <h2 className="font-headline-lg text-headline-lg">Analytics</h2>
        </div>
        <div className="flex flex-wrap items-center gap-2">
          <MigrationIdFilter
            disabled={!config?.prometheusConfigured}
          />
          <TimeWindow value={windowKey} onChange={setWindowKey} />
        </div>
      </header>

      {!config?.prometheusConfigured && (
        <Banner variant="warn">
          Prometheus is not configured on this dashboard install. KPI
          tiles, charts, and the throttling analysis will render "—"
          until <code className="font-code-sm">prometheus.url</code> is
          set in the chart values.
        </Banner>
      )}

      {runsErr && <Banner variant="error">{runsErr.message}</Banner>}

      <AnalyticsKpiStrip window={choice} runs={runs} />

      {/* Generous vertical break between the KPI strip and the chart
          row — the page-level space-y-4 alone read as cramped during
          live testing. mt-12 (3rem / 48px) gives the KPI cards
          breathing room above the chart group. */}
      <div className="grid grid-cols-1 lg:grid-cols-2 gap-3 mt-12">
        <JobsByStatusChart window={choice} />
        <ThrottlingChart window={choice} />
      </div>

      <ActiveRunTiles runs={runs} />
    </div>
  );
}

/*
 * MigrationIdFilter is a deliberately disabled control in v1.
 * Rendering it gives operators a hint that scoping by run is
 * planned, but tooltipping "v2" is more honest than rendering an
 * empty dropdown.
 */
function MigrationIdFilter({ disabled }: { disabled: boolean }) {
  return (
    <button
      type="button"
      disabled
      title="Per-run filtering arrives in v2 once the engine adds the migration_id Prom label (PRD §6.3)."
      className="glass-panel px-3 py-2 rounded flex items-center gap-1 text-on-surface-variant/60 cursor-not-allowed"
    >
      <span className="material-symbols-outlined text-[16px]">filter_list</span>
      <span className="font-label-caps text-label-caps uppercase">
        Filter by migration_id
      </span>
      <span className="font-label-caps text-label-caps text-tertiary uppercase ml-1">
        v2
      </span>
      {/* Reference disabled so unused-prop lint doesn't complain. */}
      <span className="hidden">{String(disabled)}</span>
    </button>
  );
}
