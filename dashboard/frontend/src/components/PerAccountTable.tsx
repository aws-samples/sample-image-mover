import { useEffect, useState } from "react";
import { promQuery } from "@/api/client";
import { isPrometheusUnreachable } from "@/api/hooks";
import type { PromInstantValue } from "@/api/types";
import { formatBytes, formatCount } from "@/lib/format";

/*
 * PerAccountTable — the run detail page's centerpiece (PRD §6.3).
 *
 * One row per `dest_account`. When a migrationID is supplied the
 * queries scope to that run via the `migration_id` label (workers
 * emit it as a Pushgateway grouping key — present on every scraped
 * series). With no migrationID the table stays operator-wide.
 *
 * Throttle and Rate-limited are shown as CUMULATIVE COUNTS, not
 * rates. A scaleout worker pushes its counters once on exit and the
 * pushgateway holds that value forever, so rate()/the old "/s" view
 * decayed to 0 the moment the run finished — making a completed run
 * look idle. Counts stay truthful for finished runs.
 *
 * Columns:
 *   Account          dest_account
 *   Succeeded        sum(image_mover_jobs_total{status="Succeeded", ...})
 *   Skipped          ditto for Skipped
 *   Failed           ditto for Failed (red highlight if > 0)
 *   Bytes pushed     sum(image_mover_bytes_copied_total{...})
 *   Throttle         sum(image_mover_throttle_total{...})            ← ECR 429s, cumulative
 *   Rate-limited     sum(image_mover_rate_limited_total{kind="dest", ...})  cumulative
 *   Auth refresh     image_mover_destination_auth_refresh_total{account, result}
 */

interface AccountRow {
  account: string;
  succeeded: number;
  skipped: number;
  failed: number;
  bytes: number;
  throttle: number;
  rateLimited: number;
  authOk: number;
  authError: number;
}

interface PerAccountTableProps {
  /** When set, scope every query to this run's migration_id. */
  migrationID?: string;
  /** Poll while live; fetch once and freeze when terminal. */
  live?: boolean;
}

type LoadState =
  | { kind: "loading" }
  | { kind: "ok"; rows: AccountRow[] }
  | { kind: "unavailable" }
  | { kind: "error"; message: string };

export function PerAccountTable({
  migrationID = "",
  live = true,
}: PerAccountTableProps = {}) {
  const [state, setState] = useState<LoadState>({ kind: "loading" });

  useEffect(() => {
    let cancelled = false;
    const tick = async () => {
      try {
        const rows = await fetchAllAccounts(migrationID);
        if (!cancelled) setState({ kind: "ok", rows });
      } catch (e) {
        if (cancelled) return;
        if (e instanceof Error && isPrometheusUnreachable(e)) {
          setState({ kind: "unavailable" });
        } else {
          setState({
            kind: "error",
            message: e instanceof Error ? e.message : String(e),
          });
        }
      }
    };
    tick();
    // While terminal, keep polling for a ~90s grace period before
    // freezing: the CR phase flips to Succeeded before the workers'
    // final metric push + pushgateway scrape land, so an immediate
    // stop froze the table on a stale count (e.g. "69 of 80"). See
    // ChartsPanel for the full rationale.
    if (!live) {
      let polls = 0;
      const graceId = window.setInterval(() => {
        tick();
        if (++polls >= 6) window.clearInterval(graceId);
      }, 15_000);
      return () => {
        cancelled = true;
        window.clearInterval(graceId);
      };
    }
    const id = window.setInterval(tick, 30_000);
    return () => {
      cancelled = true;
      window.clearInterval(id);
    };
  }, [migrationID, live]);

  return (
    <section className="glass-panel rounded-xl">
      <div className="px-4 py-3 border-b border-outline-variant flex items-center justify-between bg-surface-container-low">
        <div>
          <h3 className="font-headline-md text-headline-md">
            Per-destination-account
          </h3>
          <p className="text-[11px] text-on-surface-variant mt-0.5">
            {migrationID
              ? "Scoped to this run via the migration_id metric label."
              : "Operator-wide aggregate across every run."}
          </p>
        </div>
      </div>
      {renderBody(state)}
    </section>
  );
}

function renderBody(state: LoadState) {
  if (state.kind === "loading") {
    return (
      <p className="px-4 py-6 text-on-surface-variant text-body-sm">
        Querying Prometheus…
      </p>
    );
  }
  if (state.kind === "unavailable") {
    return (
      <p className="px-4 py-6 text-on-surface-variant text-body-sm">
        Prometheus is not configured on this dashboard install. Set{" "}
        <code className="font-code-sm">prometheus.url</code> in the chart
        values to populate this table.
      </p>
    );
  }
  if (state.kind === "error") {
    return (
      <p className="px-4 py-6 text-error text-body-sm">
        {state.message}
      </p>
    );
  }
  if (state.rows.length === 0) {
    return (
      <p className="px-4 py-6 text-on-surface-variant text-body-sm">
        No per-account metrics yet. Run a migration to populate this table.
      </p>
    );
  }

  return (
    <div className="overflow-x-auto">
      <table className="w-full">
        <thead>
          <tr className="bg-surface-container-high/50 border-b border-outline-variant">
            <Th>Account</Th>
            <Th align="right">Succeeded</Th>
            <Th align="right">Skipped</Th>
            <Th align="right">Failed</Th>
            <Th align="right">Bytes pushed</Th>
            <Th align="right" hint="Total 429s observed from upstream registries (cumulative)">
              Throttle
            </Th>
            <Th align="right" hint="Total operator-side waits inserted before requests (cumulative)">
              Rate-limited
            </Th>
            <Th align="right" hint="ECR token refresh attempts">
              Auth refresh
            </Th>
          </tr>
        </thead>
        <tbody className="font-code-md text-code-sm">
          {state.rows.map((r) => (
            <tr
              key={r.account}
              className={
                r.throttle > 0
                  ? "border-b border-outline-variant/30 hover:bg-surface-container-high transition-colors border-l-4 border-l-tertiary"
                  : "border-b border-outline-variant/30 hover:bg-surface-container-high transition-colors"
              }
            >
              <td className="px-4 py-3 text-primary font-bold">
                {r.account}
              </td>
              <td className="px-4 py-3 text-right">{formatCount(r.succeeded)}</td>
              <td className="px-4 py-3 text-right text-on-surface-variant">
                {formatCount(r.skipped)}
              </td>
              <td
                className={`px-4 py-3 text-right ${r.failed > 0 ? "text-error font-bold" : "text-on-surface-variant"}`}
              >
                {formatCount(r.failed)}
              </td>
              <td className="px-4 py-3 text-right">{formatBytes(r.bytes)}</td>
              <td
                className={`px-4 py-3 text-right ${r.throttle > 0 ? "text-tertiary font-bold" : "text-on-surface-variant"}`}
              >
                {formatCount(r.throttle)}
              </td>
              <td
                className={`px-4 py-3 text-right ${r.rateLimited > 0 ? "text-primary" : "text-on-surface-variant"}`}
              >
                {formatCount(r.rateLimited)}
              </td>
              <td className="px-4 py-3 text-right">
                <span className="text-secondary">{r.authOk} ok</span>
                {r.authError > 0 && (
                  <span className="text-error ml-2">{r.authError} err</span>
                )}
              </td>
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  );
}

function Th({
  children,
  align = "left",
  hint,
}: {
  children: React.ReactNode;
  align?: "left" | "right";
  hint?: string;
}) {
  return (
    <th
      className={`${align === "right" ? "text-right" : "text-left"} px-4 py-3 font-label-caps text-label-caps text-on-surface-variant uppercase tracking-wider`}
      title={hint}
    >
      <span className="inline-flex items-center gap-1">
        {children}
        {hint && (
          <span className="material-symbols-outlined text-[11px] text-on-surface-variant/60">
            info
          </span>
        )}
      </span>
    </th>
  );
}

/*
 * fetchAllAccounts runs the seven Prometheus queries we need and
 * stitches them into rows keyed by `dest_account`. Done in
 * parallel — they're independent and the backend's proxy handles
 * each as a separate upstream call.
 */
async function fetchAllAccounts(migrationID: string): Promise<AccountRow[]> {
  // Build a label selector fragment. When scoped to a run we filter on
  // migration_id (workers emit it as a grouping key); the auth-refresh
  // metric is operator-level and not per-run, so it ignores the scope.
  const mid = migrationID
    ? `migration_id="${migrationID.replace(/"/g, '\\"')}"`
    : "";
  const sel = (extra: string): string => {
    const parts = [mid, extra].filter(Boolean);
    return parts.length ? `{${parts.join(",")}}` : "";
  };

  const [
    succeeded,
    skipped,
    failed,
    bytes,
    throttle,
    rateLimited,
    authOk,
    authError,
  ] = await Promise.all([
    instantVector(
      `sum by (dest_account) (image_mover_jobs_total${sel(`status="Succeeded"`)})`,
      "dest_account",
    ),
    instantVector(
      `sum by (dest_account) (image_mover_jobs_total${sel(`status="Skipped"`)})`,
      "dest_account",
    ),
    instantVector(
      `sum by (dest_account) (image_mover_jobs_total${sel(`status="Failed"`)})`,
      "dest_account",
    ),
    instantVector(
      `sum by (dest_account) (image_mover_bytes_copied_total${sel("")})`,
      "dest_account",
    ),
    // Cumulative counts, not rate() — see the file header for why.
    instantVector(
      `sum by (dest_account) (image_mover_throttle_total${sel("")})`,
      "dest_account",
    ),
    instantVector(
      `sum by (dest_account) (image_mover_rate_limited_total${sel(`kind="dest"`)})`,
      "dest_account",
    ),
    // Auth-refresh is an operator-level metric (no migration_id label),
    // so it stays unscoped regardless of the run filter.
    instantVector(
      `sum by (account) (image_mover_destination_auth_refresh_total{result="ok"})`,
      "account",
    ),
    instantVector(
      `sum by (account) (image_mover_destination_auth_refresh_total{result="error"})`,
      "account",
    ),
  ]);

  // Union the keyspaces. An account that only ever skipped jobs
  // should still get a row; same for an account with only auth
  // refresh activity (cold migration).
  const accounts = new Set<string>([
    ...succeeded.keys(),
    ...skipped.keys(),
    ...failed.keys(),
    ...bytes.keys(),
    ...throttle.keys(),
    ...rateLimited.keys(),
    ...authOk.keys(),
    ...authError.keys(),
  ]);
  return [...accounts]
    .filter((a) => a !== "")
    .sort()
    .map((account) => ({
      account,
      succeeded: succeeded.get(account) ?? 0,
      skipped: skipped.get(account) ?? 0,
      failed: failed.get(account) ?? 0,
      bytes: bytes.get(account) ?? 0,
      throttle: throttle.get(account) ?? 0,
      rateLimited: rateLimited.get(account) ?? 0,
      authOk: authOk.get(account) ?? 0,
      authError: authError.get(account) ?? 0,
    }));
}

async function instantVector(
  query: string,
  labelKey: string,
): Promise<Map<string, number>> {
  const resp = await promQuery(query);
  const out = new Map<string, number>();
  if (resp.status !== "success" || !resp.data) return out;
  for (const v of resp.data.result as PromInstantValue[]) {
    const id = v.metric[labelKey];
    if (!id) continue;
    const val = parseFloat(v.value[1]);
    if (Number.isFinite(val)) out.set(id, val);
  }
  return out;
}
