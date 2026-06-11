import { useState } from "react";
import { getConfigMap } from "@/api/client";
import { useFetch } from "@/api/hooks";
import type { MigrationRun } from "@/api/types";

interface Props {
  run: MigrationRun;
}

/*
 * SpecSummary — read-only restatement of the spec in plain English
 * (PRD §6.3 "Spec summary").
 *
 * The routes ConfigMap raw YAML lives in a collapsed code block —
 * v1 doesn't parse the routes file in the dashboard (the operator
 * is the authoritative parser; duplicating the logic is asking for
 * drift). Operators who need to know "which rule maps where" expand
 * the block.
 *
 * Default-value annotations make it obvious when an operator is
 * relying on a default vs. overriding it. The 8 TPS PutImage quota
 * note is from the engine's defaults, not made up here.
 */
export function SpecSummary({ run }: Props) {
  const filters = describeFilters(run);
  const concurrency = describeConcurrency(run);
  const toggles = describeToggles(run);

  return (
    <section className="glass-panel rounded-xl p-4 space-y-4">
      <h3 className="font-headline-md text-headline-md">Spec</h3>

      <KeyValue label="Source registry">
        <span className="font-code-md">{run.spec.source.url}</span>
        <span className="text-on-surface-variant text-body-sm ml-2">
          (auth: secret{" "}
          <code className="font-code-sm">
            {run.spec.source.authSecretRef.namespace}/
            {run.spec.source.authSecretRef.name}
          </code>
          )
        </span>
      </KeyValue>

      <RoutesBlock
        cmName={run.spec.routesConfigMapRef.name}
        cmNamespace={run.spec.routesConfigMapRef.namespace}
      />

      <KeyValue label="Filters">
        <p>{filters}</p>
      </KeyValue>

      <KeyValue label="Concurrency">
        <p>{concurrency}</p>
      </KeyValue>

      <KeyValue label="Toggles">
        <p>{toggles}</p>
      </KeyValue>
    </section>
  );
}

function KeyValue({
  label,
  children,
}: {
  label: string;
  children: React.ReactNode;
}) {
  return (
    <div className="grid grid-cols-1 md:grid-cols-[160px_1fr] gap-2 md:gap-4 items-baseline">
      <div className="font-label-caps text-label-caps text-on-surface-variant uppercase tracking-widest">
        {label}
      </div>
      <div className="text-body-md text-on-surface">{children}</div>
    </div>
  );
}

function RoutesBlock({
  cmName,
  cmNamespace,
}: {
  cmName: string;
  cmNamespace: string;
}) {
  const [expanded, setExpanded] = useState(false);

  // Lazy-fetch the configmap only when the block is expanded. Saves
  // a round-trip on the initial render of every detail page.
  const { data, error } = useFetch(
    () => (expanded ? getConfigMap(cmName) : Promise.resolve(null)),
    [expanded, cmName],
  );

  const yaml =
    data?.data?.["routes.yaml"] ??
    data?.data?.["routes.yml"] ??
    data?.data?.["routes"] ??
    "";

  return (
    <KeyValue label="Routes">
      <div className="space-y-2">
        <div className="flex items-center gap-2 flex-wrap">
          <code className="font-code-sm">
            {cmNamespace}/{cmName}
          </code>
          <button
            type="button"
            onClick={() => setExpanded((v) => !v)}
            className="text-primary hover:underline text-body-sm"
          >
            {expanded ? "Collapse YAML" : "Show YAML"}
          </button>
        </div>
        {expanded && error && (
          <p className="text-body-sm text-error">{error.message}</p>
        )}
        {expanded && data && (
          <pre className="bg-surface-container-low border border-outline-variant rounded p-3 font-code-sm text-code-sm overflow-x-auto whitespace-pre">
            {yaml || "(no routes.yaml key in configmap)"}
          </pre>
        )}
      </div>
    </KeyValue>
  );
}

function describeFilters(run: MigrationRun): string {
  const f = run.spec.filters;
  if (!f) return "No filters; matches all repos and tags.";
  const parts: string[] = [];
  if (f.includeRepos?.length)
    parts.push(`includes ${f.includeRepos.map((r) => `\`${r}\``).join(", ")}`);
  if (f.excludeRepos?.length)
    parts.push(`excludes ${f.excludeRepos.map((r) => `\`${r}\``).join(", ")}`);
  if (f.includeTags?.length)
    parts.push(`tags include ${f.includeTags.map((t) => `\`${t}\``).join(", ")}`);
  if (f.excludeTags?.length)
    parts.push(`tags exclude ${f.excludeTags.map((t) => `\`${t}\``).join(", ")}`);
  if (f.maxAgeDays) parts.push(`max age ${f.maxAgeDays} days`);
  if (f.minLastPullDays) parts.push(`min last pull ${f.minLastPullDays} days`);
  return parts.length === 0
    ? "No filters; matches all repos and tags."
    : parts.join("; ");
}

function describeConcurrency(run: MigrationRun): string {
  const c = run.spec.concurrency ?? {};
  const workers = c.workers ?? 32;
  const dest = c.perDestAccountPushesPerSec;
  const src = c.perSourcePullsPerSec;

  const parts: string[] = [];
  parts.push(`${workers} workers${c.workers == null ? " (default)" : ""}`);
  parts.push(
    dest != null
      ? `${dest} pushes/sec/account`
      : "8 pushes/sec/account (default; AWS PutImage quota is 10 TPS)",
  );
  parts.push(
    src != null && src > 0
      ? `${src} pulls/sec from source`
      : "unlimited source pulls (default)",
  );
  return parts.join(", ");
}

function describeToggles(run: MigrationRun): string {
  const flags: string[] = [];
  if (run.spec.dryRun) flags.push("dryRun");
  if (run.spec.disableReferrers) flags.push("disableReferrers");
  if (run.spec.includeReferrerTags) flags.push("includeReferrerTags");
  if (run.spec.pause) flags.push("paused");
  return flags.length === 0 ? "(all defaults)" : flags.join(", ");
}
