/*
 * Formatting helpers for the dashboard UI. Pure functions, no React.
 *
 * Conventions:
 *   - Bytes use IEC binary units (KiB, MiB, ...) to match the
 *     operator's CSV summary artifact and Prometheus output.
 *   - Rates show "j/s" for jobs/sec to match the underlying metric;
 *     0 collapses to a dash so terminal runs aren't cluttered.
 *   - Relative timestamps cap at "1y+" — runs older than that are
 *     edge cases not worth a dedicated branch.
 */

export function formatBytes(bytes: number | null | undefined): string {
  if (bytes == null || !Number.isFinite(bytes)) return "—";
  if (bytes <= 0) return "0 B";
  const units = ["B", "KiB", "MiB", "GiB", "TiB", "PiB"];
  let i = 0;
  let v = bytes;
  while (v >= 1024 && i < units.length - 1) {
    v /= 1024;
    i++;
  }
  // Two decimals for sub-100 values, one for sub-1000, none beyond.
  // Matches the precision the mocks display ("1.2 TB", "8.4 TB").
  const precision = v < 10 ? 2 : v < 100 ? 1 : 0;
  return `${v.toFixed(precision)} ${units[i]}`;
}

export function formatRate(jobsPerSec: number | null | undefined): string {
  if (jobsPerSec == null || !Number.isFinite(jobsPerSec)) return "—";
  if (jobsPerSec === 0) return "0 j/s";
  if (jobsPerSec < 1) return `${jobsPerSec.toFixed(2)} j/s`;
  if (jobsPerSec < 100) return `${jobsPerSec.toFixed(1)} j/s`;
  return `${Math.round(jobsPerSec).toLocaleString()} j/s`;
}

/*
 * formatRelative converts an ISO timestamp into "3m ago", "2h ago",
 * etc. Returns "—" for null/undefined/invalid. The reference time is
 * injected so tests stay deterministic.
 */
export function formatRelative(
  iso: string | null | undefined,
  now: Date = new Date(),
): string {
  if (!iso) return "—";
  const t = new Date(iso).getTime();
  if (!Number.isFinite(t)) return "—";
  const seconds = Math.max(0, Math.round((now.getTime() - t) / 1000));
  if (seconds < 60) return `${seconds}s ago`;
  const minutes = Math.round(seconds / 60);
  if (minutes < 60) return `${minutes}m ago`;
  const hours = Math.round(minutes / 60);
  if (hours < 24) return `${hours}h ago`;
  const days = Math.round(hours / 24);
  if (days < 365) return `${days}d ago`;
  return `1y+ ago`;
}

export function formatPercent(
  ratio: number | null | undefined,
  digits = 1,
): string {
  if (ratio == null || !Number.isFinite(ratio)) return "—";
  return `${(ratio * 100).toFixed(digits)}%`;
}

export function formatCount(n: number | null | undefined): string {
  if (n == null || !Number.isFinite(n)) return "—";
  return n.toLocaleString();
}
