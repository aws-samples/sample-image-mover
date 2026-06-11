/*
 * Banner — full-width yellow/red strip across the top of the page.
 * Used for the empty/error states from PRD §6.9 (K8s watch
 * disconnected, Prometheus unreachable, RBAC misinstall).
 *
 * variant=warn → tertiary palette (amber); variant=error → error
 * palette (coral). Avoids using `info` since the Live pill in the
 * top app bar already covers the "all good" affordance.
 */
interface Props {
  variant: "warn" | "error";
  children: React.ReactNode;
}

export function Banner({ variant, children }: Props) {
  const palette =
    variant === "warn"
      ? "bg-tertiary/10 border-tertiary/40 text-tertiary"
      : "bg-error/10 border-error/40 text-error";
  const icon = variant === "warn" ? "warning" : "error";
  return (
    <div
      role="alert"
      className={`flex items-center gap-2 border ${palette} px-4 py-2 rounded-lg`}
    >
      <span className="material-symbols-outlined text-[18px]">{icon}</span>
      <div className="font-body-sm text-body-sm">{children}</div>
    </div>
  );
}
