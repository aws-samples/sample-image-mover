import { getPermissions } from "@/api/client";
import { useFetch } from "@/api/hooks";
import type { PermissionCheck } from "@/api/types";
import { Banner } from "./Banner";

/*
 * MisinstallBanner — surfaces the §6.9 "Forbidden (dashboard SA
 * missing a permission)" state.
 *
 * Renders ONLY when the SAR self-check returns at least one denied
 * verb. v1 has no per-user authz (PRD §6.7), so a denied check
 * means the chart's RBAC manifests didn't apply — the operator
 * should `helm upgrade` the dashboard chart and try again.
 *
 * The banner names the missing verb/resource so the operator can
 * jump straight to the right ClusterRole rule.
 */
export function MisinstallBanner() {
  const { data, error } = useFetch(() => getPermissions(), []);

  // If the endpoint itself is unreachable, don't render anything —
  // the page-level error states will handle it. The misinstall
  // banner is specifically for "endpoint works, RBAC denied".
  if (error || !data) return null;

  const denied = data.checks.filter((c) => !c.allowed);
  if (denied.length === 0) return null;

  return (
    <Banner variant="error">
      <strong>Dashboard ServiceAccount is missing required permissions.</strong>{" "}
      Apply the chart's RBAC manifests with{" "}
      <code className="font-code-sm">
        helm upgrade image-mover-dashboard
      </code>
      .
      <ul className="mt-2 list-disc list-inside text-body-sm space-y-0.5">
        {denied.map((c) => (
          <li key={describeCheck(c)}>
            <code className="font-code-sm">{describeCheck(c)}</code>
            {c.reason && (
              <span className="text-on-surface-variant"> — {c.reason}</span>
            )}
          </li>
        ))}
      </ul>
    </Banner>
  );
}

function describeCheck(c: PermissionCheck): string {
  const target = c.group ? `${c.group}/${c.resource}` : c.resource;
  return c.namespace
    ? `${c.verb} ${target} in ${c.namespace}`
    : `${c.verb} ${target} (cluster-wide)`;
}
