import { useCallback, useEffect, useState } from "react";
import { listMigrationRuns } from "@/api/client";
import { useFetch, useStream } from "@/api/hooks";
import { Banner } from "@/components/Banner";
import { KpiStrip } from "@/components/KpiStrip";
import { PreflightTile } from "@/components/PreflightTile";
import { RunsTable } from "@/components/RunsTable";
import type { WatchEvent } from "@/api/types";

interface Props {
  onLiveChange: (connected: boolean) => void;
}

/*
 * RunsList — index page for every MigrationRun visible to the
 * dashboard. Hosts the Bento KPI strip + the runs table; the table
 * owns its own per-row Prometheus lookups.
 *
 * SSE drives a re-fetch on any add/modify/delete event. We also
 * forward the live-connection state up to App so the top-bar pill
 * reflects it.
 */
export function RunsList({ onLiveChange }: Props) {
  const { data, error, refresh } = useFetch(() => listMigrationRuns(), []);
  const [searchQuery, setSearchQuery] = useState("");

  const handleStream = useCallback(
    (_e: WatchEvent) => {
      refresh();
    },
    [refresh],
  );
  const { connected } = useStream(handleStream);

  // Forward connection state up to the App so the top bar pill can
  // reflect it. Only fires when `connected` flips, not every render.
  useEffect(() => {
    onLiveChange(connected);
  }, [connected, onLiveChange]);

  // 403 surfaces via the App-level MisinstallBanner (PRD §6.9). No
  // need for a duplicate here.
  const runs = data?.items ?? [];

  return (
    <div className="space-y-4">
      <KpiStrip runs={data} />
      <PreflightTile />

      <section className="glass-panel rounded-xl overflow-hidden flex flex-col">
        <div className="px-4 py-3 border-b border-outline-variant flex justify-between items-center bg-surface-container-low">
          <h2 className="font-headline-md text-headline-md">
            Recent Migration Runs
          </h2>
          <div className="flex gap-2">
            <SearchInput value={searchQuery} onChange={setSearchQuery} />
            <FilterButton />
          </div>
        </div>

        <RunsTable
          runs={runs}
          onPauseChange={refresh}
          searchQuery={searchQuery}
        />

        <div className="px-4 py-3 bg-surface-container-low border-t border-outline-variant flex justify-between items-center">
          <div className="text-body-sm text-on-surface-variant">
            Showing{" "}
            <span className="text-on-surface font-bold">{runs.length}</span>{" "}
            run{runs.length === 1 ? "" : "s"}
          </div>
          {!connected && (
            <span className="text-body-sm text-error">
              Live connection lost — retrying
            </span>
          )}
        </div>
      </section>

      {error && <Banner variant="error">{error.message}</Banner>}
    </div>
  );
}

function SearchInput({
  value,
  onChange,
}: {
  value: string;
  onChange: (v: string) => void;
}) {
  return (
    <div className="relative">
      <span className="material-symbols-outlined absolute left-2 top-1.5 text-on-surface-variant text-[18px]">
        search
      </span>
      <input
        type="text"
        placeholder="Search ID..."
        value={value}
        onChange={(e) => onChange(e.target.value)}
        className="bg-surface-dim border border-outline-variant rounded px-3 py-2 pl-8 text-body-sm font-code-md focus:border-primary outline-none transition-all w-64"
      />
    </div>
  );
}

function FilterButton() {
  // Visual placeholder; actual filter UI lands in D5 (analytics page
  // owns the filter combo-box and we'll lift it here for parity).
  return (
    <button
      type="button"
      className="glass-panel px-2 py-1 rounded flex items-center gap-1 text-on-surface-variant hover:text-on-surface transition-colors"
      title="Filters land in D5"
      disabled
    >
      <span className="material-symbols-outlined text-[16px]">filter_list</span>
      <span className="font-label-caps text-label-caps uppercase">Filter</span>
    </button>
  );
}

