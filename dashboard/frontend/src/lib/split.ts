/*
 * Helpers that return formatted value + unit pairs, so KPI cards
 * can render the unit at a smaller font size than the number.
 *
 * They mirror the corresponding `format*` helpers; the unit string
 * matches what those helpers append after the space.
 */

export interface ValueUnit {
  /** Formatted numeric portion. "—" for nullish/non-finite. */
  value: string;
  /** Unit token ("jobs/sec", "TiB", etc.). Empty when value is "—". */
  unit: string;
}

export function splitBytes(bytes: number | null | undefined): ValueUnit {
  if (bytes == null || !Number.isFinite(bytes)) return { value: "—", unit: "" };
  if (bytes <= 0) return { value: "0", unit: "B" };
  const units = ["B", "KiB", "MiB", "GiB", "TiB", "PiB"];
  let i = 0;
  let v = bytes;
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024;
    i++;
  }
  const precision = v < 10 ? 2 : v < 100 ? 1 : 0;
  return { value: v.toFixed(precision), unit: units[i] };
}

export function splitRate(jobsPerSec: number | null | undefined): ValueUnit {
  if (jobsPerSec == null || !Number.isFinite(jobsPerSec))
    return { value: "—", unit: "" };
  if (jobsPerSec === 0) return { value: "0", unit: "jobs/sec" };
  if (jobsPerSec < 1) return { value: jobsPerSec.toFixed(2), unit: "jobs/sec" };
  if (jobsPerSec < 100) return { value: jobsPerSec.toFixed(1), unit: "jobs/sec" };
  return { value: Math.round(jobsPerSec).toLocaleString(), unit: "jobs/sec" };
}
