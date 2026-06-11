/*
 * TimeWindow — pill toggle for LIVE / 1h / 6h / 24h ranges.
 *
 * PRD §6.4: "LIVE polls at 5s; the others are static range queries."
 * The component is dumb — it owns the visual state but consumers
 * decide what to do with the (windowSec, refreshIntervalMs) pair.
 *
 * `step` is exposed so chart consumers can pass it to range queries
 * without re-deriving it. It scales with the window so the chart
 * stays at ~60-180 buckets regardless of range.
 */

export type WindowKey = "live" | "1h" | "6h" | "24h";

export interface WindowChoice {
  key: WindowKey;
  label: string;
  /** Range covered by the chart, in seconds. */
  windowSec: number;
  /** Step granularity for query_range, in seconds. */
  stepSec: number;
  /** How often to re-poll the chart data. */
  refreshIntervalMs: number;
}

const CHOICES: WindowChoice[] = [
  { key: "live", label: "LIVE", windowSec: 5 * 60, stepSec: 15, refreshIntervalMs: 5_000 },
  { key: "1h",   label: "1H",   windowSec: 60 * 60, stepSec: 60, refreshIntervalMs: 30_000 },
  { key: "6h",   label: "6H",   windowSec: 6 * 60 * 60, stepSec: 5 * 60, refreshIntervalMs: 60_000 },
  { key: "24h",  label: "24H",  windowSec: 24 * 60 * 60, stepSec: 15 * 60, refreshIntervalMs: 60_000 },
];

export function getWindowChoice(key: WindowKey): WindowChoice {
  return CHOICES.find((c) => c.key === key) ?? CHOICES[0];
}

interface Props {
  value: WindowKey;
  onChange: (k: WindowKey) => void;
}

export function TimeWindow({ value, onChange }: Props) {
  return (
    <div className="flex bg-surface-container rounded-lg p-1 border border-outline-variant">
      {CHOICES.map((c) => {
        const active = c.key === value;
        return (
          <button
            type="button"
            key={c.key}
            onClick={() => onChange(c.key)}
            className={
              active
                ? "px-3 py-1 font-label-caps text-label-caps bg-secondary-container text-on-secondary-container rounded-md uppercase tracking-widest"
                : "px-3 py-1 font-label-caps text-label-caps text-on-surface-variant hover:text-on-surface uppercase tracking-widest"
            }
          >
            {c.label}
          </button>
        );
      })}
    </div>
  );
}
