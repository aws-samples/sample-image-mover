import type { Condition } from "@/api/types";
import { formatRelative } from "@/lib/format";

interface Props {
  conditions: Condition[] | undefined;
}

/*
 * Conditions — flat list of .status.conditions entries (PRD §6.3
 * "Conditions block"). The Failed condition is the visual anchor:
 * `condition.type=Running, status=False, reason=JobFailures` is
 * what an on-call engineer reads first. Render that one first and
 * with the error palette.
 */
export function Conditions({ conditions }: Props) {
  if (!conditions || conditions.length === 0) {
    return (
      <Panel title="Conditions">
        <p className="text-on-surface-variant text-body-sm">
          No conditions reported yet.
        </p>
      </Panel>
    );
  }

  // Sort failures first, then by recency. Operators want the "what
  // went wrong?" answer at the top.
  const sorted = [...conditions].sort((a, b) => {
    const af = isFailureCondition(a) ? 0 : 1;
    const bf = isFailureCondition(b) ? 0 : 1;
    if (af !== bf) return af - bf;
    return (b.lastTransitionTime ?? "").localeCompare(
      a.lastTransitionTime ?? "",
    );
  });

  return (
    <Panel title="Conditions">
      <ul className="space-y-2">
        {sorted.map((c, i) => (
          <li
            key={`${c.type}-${i}`}
            className={`flex items-start gap-3 p-3 rounded-lg ${
              isFailureCondition(c)
                ? "bg-error/10 border border-error/30"
                : "bg-surface-container-low border border-outline-variant"
            }`}
          >
            <ConditionIcon condition={c} />
            <div className="flex-1 min-w-0">
              <div className="flex flex-wrap items-baseline gap-2">
                <span className="font-bold text-on-surface">{c.type}</span>
                <span
                  className={`font-label-caps text-label-caps uppercase ${
                    isFailureCondition(c) ? "text-error" : "text-on-surface-variant"
                  }`}
                >
                  {c.status}
                </span>
                {c.reason && (
                  <code className="font-code-sm text-code-sm text-on-surface-variant">
                    {c.reason}
                  </code>
                )}
                {c.lastTransitionTime && (
                  <span
                    className="ml-auto text-body-sm text-on-surface-variant"
                    title={c.lastTransitionTime}
                  >
                    {formatRelative(c.lastTransitionTime)}
                  </span>
                )}
              </div>
              {c.message && (
                <p className="text-body-sm text-on-surface mt-1">{c.message}</p>
              )}
            </div>
          </li>
        ))}
      </ul>
    </Panel>
  );
}

function isFailureCondition(c: Condition): boolean {
  // The reconciler emits `Running: False, reason=JobFailures` on a
  // failed run. Anything with `status=False` and a non-empty reason
  // is a failure-equivalent for visual treatment.
  if (c.status === "False" && c.reason && c.reason !== "Completed") return true;
  return false;
}

function ConditionIcon({ condition }: { condition: Condition }) {
  if (isFailureCondition(condition)) {
    return (
      <span
        className="material-symbols-outlined text-error text-[20px] mt-0.5"
        style={{ fontVariationSettings: "'FILL' 1" }}
      >
        error
      </span>
    );
  }
  if (condition.status === "True") {
    return (
      <span className="material-symbols-outlined text-secondary text-[20px] mt-0.5">
        check_circle
      </span>
    );
  }
  return (
    <span className="material-symbols-outlined text-on-surface-variant text-[20px] mt-0.5">
      info
    </span>
  );
}

function Panel({ title, children }: { title: string; children: React.ReactNode }) {
  return (
    <section className="glass-panel rounded-xl p-4">
      <h3 className="font-headline-md text-headline-md mb-3">{title}</h3>
      {children}
    </section>
  );
}
