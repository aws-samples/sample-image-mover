import type { MigrationRunTotals, MigrationRunPhase } from "@/api/types";
import { formatCount } from "@/lib/format";

interface Props {
  totals?: MigrationRunTotals;
  phase?: MigrationRunPhase;
}

/*
 * ProgressBar — stacked horizontal bar showing succeeded / skipped /
 * failed / remaining segments, plus a count triplet underneath.
 *
 * Shimmer animation is applied to the leading segment only when the
 * run is currently Running (PRD §6.2). Terminal runs are static —
 * the shimmer would imply continued work where there is none.
 *
 * If `planned == 0` (e.g. the run hasn't been planned yet), the
 * component renders a placeholder bar with no segments and "—" for
 * the totals — better than a divide-by-zero or a misleading 100%.
 */
export function ProgressBar({ totals, phase }: Props) {
  const planned = totals?.planned ?? 0;
  const succeeded = totals?.succeeded ?? 0;
  const skipped = totals?.skipped ?? 0;
  const failed = totals?.failed ?? 0;
  const remaining = Math.max(0, planned - succeeded - skipped - failed);

  if (planned <= 0) {
    return (
      <div className="flex flex-col gap-1.5">
        <div className="h-1.5 w-full bg-surface-container-highest rounded-full" />
        <div className="text-[9px] font-label-caps text-on-surface-variant">
          Awaiting plan
        </div>
      </div>
    );
  }

  const pct = (n: number) => (n / planned) * 100;
  const isRunning = phase === "Running";

  return (
    <div className="flex flex-col gap-1.5">
      <div className="h-1.5 w-full bg-surface-container-highest rounded-full overflow-hidden flex relative">
        {succeeded > 0 && (
          <div
            className="h-full bg-primary relative"
            style={{ width: `${pct(succeeded)}%` }}
          >
            {isRunning && (
              <div className="absolute inset-0 bg-white/20 animate-shimmer" />
            )}
          </div>
        )}
        {skipped > 0 && (
          <div
            className="h-full bg-tertiary"
            style={{ width: `${pct(skipped)}%` }}
          />
        )}
        {failed > 0 && (
          <div
            className="h-full bg-error"
            style={{ width: `${pct(failed)}%` }}
          />
        )}
        {remaining > 0 && (
          <div
            className="h-full bg-outline-variant"
            style={{ width: `${pct(remaining)}%` }}
          />
        )}
      </div>
      <div className="flex justify-between gap-3 text-[9px] font-label-caps text-on-surface-variant">
        <span>{formatCount(succeeded)} Succeeded</span>
        <span>{formatCount(skipped)} Skipped</span>
        <span>{formatCount(failed)} Failed</span>
      </div>
    </div>
  );
}
