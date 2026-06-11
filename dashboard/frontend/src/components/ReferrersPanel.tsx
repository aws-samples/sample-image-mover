import { useEffect, useState } from "react";
import { promQuery } from "@/api/client";
import { isPrometheusUnreachable } from "@/api/hooks";
import type { PromInstantValue } from "@/api/types";
import { formatCount } from "@/lib/format";

/*
 * ReferrersPanel — surfaces the operator's referrer-discovery and
 * referrer-copy outcomes from Prometheus (PRD §6.3 "Referrers
 * panel").
 *
 * Two sub-panels:
 *   1. Outcome by kind (signature/sbom/attestation/other) and
 *      status (copied/skipped/failed)
 *   2. Discovery method (referrers_api / tag_scheme / fallback_tag /
 *      none) — a high "none" count for an image catalog known to be
 *      signed already has a runbook entry; this panel makes the gap
 *      visible.
 *
 * Operator-wide aggregate, like PerAccountTable. Per-run scoping is
 * a v2 ask.
 */

type Status = "copied" | "skipped" | "failed";
type Kind = "signature" | "sbom" | "attestation" | "other";
type Method = "referrers_api" | "tag_scheme" | "fallback_tag" | "none";

interface ReferrerData {
  byKindStatus: Map<string, number>;        // key=`${kind}|${status}`
  byMethod: Map<Method, number>;
}

const KINDS: Kind[] = ["signature", "sbom", "attestation", "other"];
const STATUSES: Status[] = ["copied", "skipped", "failed"];
const METHODS: Method[] = ["referrers_api", "tag_scheme", "fallback_tag", "none"];

type State =
  | { kind: "loading" }
  | { kind: "ok"; data: ReferrerData }
  | { kind: "unavailable" }
  | { kind: "error"; message: string };

export function ReferrersPanel({ live = true }: { live?: boolean } = {}) {
  const [state, setState] = useState<State>({ kind: "loading" });

  useEffect(() => {
    let cancelled = false;
    const tick = async () => {
      try {
        const data = await fetchReferrers();
        if (!cancelled) setState({ kind: "ok", data });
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
    // Detail page polls at 60s while live — see ChartsPanel. Once the
    // run is terminal we fetch once and stop; the metrics are frozen.
    if (!live) {
      return () => {
        cancelled = true;
      };
    }
    const id = window.setInterval(tick, 60_000);
    return () => {
      cancelled = true;
      window.clearInterval(id);
    };
  }, [live]);

  return (
    <section className="glass-panel rounded-xl p-4 space-y-4">
      <h3 className="font-headline-md text-headline-md">Referrers</h3>
      {state.kind === "loading" && (
        <p className="text-on-surface-variant text-body-sm">Querying…</p>
      )}
      {state.kind === "unavailable" && (
        <p className="text-on-surface-variant text-body-sm">
          Prometheus not configured.
        </p>
      )}
      {state.kind === "error" && (
        <p className="text-error text-body-sm">{state.message}</p>
      )}
      {state.kind === "ok" && <ReferrerBody data={state.data} />}
    </section>
  );
}

function ReferrerBody({ data }: { data: ReferrerData }) {
  const totalSeen = [...data.byKindStatus.values()].reduce((a, b) => a + b, 0);
  if (totalSeen === 0) {
    return (
      <p className="text-on-surface-variant text-body-sm">
        No referrers observed yet. This is normal for unsigned image
        catalogs.
      </p>
    );
  }

  return (
    <>
      <div className="overflow-x-auto">
        <table className="w-full">
          <thead>
            <tr className="bg-surface-container-high/50 border-b border-outline-variant">
              <th className="text-left px-4 py-2 font-label-caps text-label-caps text-on-surface-variant uppercase">
                Kind
              </th>
              {STATUSES.map((s) => (
                <th
                  key={s}
                  className="text-right px-4 py-2 font-label-caps text-label-caps text-on-surface-variant uppercase"
                >
                  {s}
                </th>
              ))}
            </tr>
          </thead>
          <tbody className="font-code-md text-code-sm">
            {KINDS.map((kind) => (
              <tr
                key={kind}
                className="border-b border-outline-variant/30"
              >
                <td className="px-4 py-2 capitalize">{kind}</td>
                {STATUSES.map((status) => {
                  const v = data.byKindStatus.get(`${kind}|${status}`) ?? 0;
                  const cls =
                    status === "failed" && v > 0
                      ? "text-error font-bold"
                      : status === "copied"
                        ? "text-on-surface"
                        : "text-on-surface-variant";
                  return (
                    <td
                      key={status}
                      className={`px-4 py-2 text-right ${cls}`}
                    >
                      {formatCount(v)}
                    </td>
                  );
                })}
              </tr>
            ))}
          </tbody>
        </table>
      </div>

      <div>
        <p className="font-label-caps text-label-caps text-on-surface-variant uppercase tracking-widest mb-2">
          Discovery method
        </p>
        <div className="flex flex-wrap gap-2">
          {METHODS.map((m) => {
            const v = data.byMethod.get(m) ?? 0;
            const palette =
              m === "none" && v > 0
                ? "border-tertiary/40 bg-tertiary/10 text-tertiary"
                : "border-outline-variant bg-surface-container-low text-on-surface";
            return (
              <span
                key={m}
                className={`inline-flex items-center gap-1.5 px-2 py-0.5 rounded border ${palette}`}
                title={
                  m === "none"
                    ? "Discovery returned nothing for this image — expected for unsigned catalogs"
                    : undefined
                }
              >
                <code className="font-code-sm text-code-sm">{m}</code>
                <span className="font-code-sm text-code-sm font-bold">
                  {formatCount(v)}
                </span>
              </span>
            );
          })}
        </div>
      </div>
    </>
  );
}

async function fetchReferrers(): Promise<ReferrerData> {
  const [outcomes, methods] = await Promise.all([
    instantTwoLabel(
      `sum by (kind, status) (image_mover_referrers_total)`,
      "kind",
      "status",
    ),
    instantOneLabel(
      `sum by (method) (image_mover_referrer_discovery_total)`,
      "method",
    ),
  ]);
  return {
    byKindStatus: outcomes,
    byMethod: methods as Map<Method, number>,
  };
}

async function instantOneLabel(
  query: string,
  labelKey: string,
): Promise<Map<string, number>> {
  const resp = await promQuery(query);
  const out = new Map<string, number>();
  if (resp.status !== "success" || !resp.data) return out;
  for (const v of resp.data.result as PromInstantValue[]) {
    const id = v.metric[labelKey];
    const val = parseFloat(v.value[1]);
    if (id && Number.isFinite(val)) out.set(id, val);
  }
  return out;
}

async function instantTwoLabel(
  query: string,
  a: string,
  b: string,
): Promise<Map<string, number>> {
  const resp = await promQuery(query);
  const out = new Map<string, number>();
  if (resp.status !== "success" || !resp.data) return out;
  for (const v of resp.data.result as PromInstantValue[]) {
    const av = v.metric[a];
    const bv = v.metric[b];
    const val = parseFloat(v.value[1]);
    if (av && bv && Number.isFinite(val)) out.set(`${av}|${bv}`, val);
  }
  return out;
}
