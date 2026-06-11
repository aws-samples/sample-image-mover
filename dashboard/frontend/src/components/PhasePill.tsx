import type { MigrationRunPhase } from "@/api/types";

/*
 * PhasePill — visual representation of a MigrationRun's phase.
 *
 * Vocabulary mirrors PRD §6.2:
 *   Running    pulsing primary dot, primary palette
 *   Succeeded  filled check_circle, secondary (lavender) palette
 *   Failed     filled error, error (coral) palette
 *   Paused     static dot, tertiary (amber) palette
 *   Pending    outline + spinner, muted palette
 *   Planning   same as Pending — both transient pre-Running phases
 *   ""         "Unknown" muted; appears briefly between create+observe
 *
 * `transient` is set true while a pause/unpause PATCH is in flight
 * to render "Pausing…"/"Resuming…" without changing the phase value.
 */
interface Props {
  phase?: MigrationRunPhase;
  transient?: "pausing" | "resuming";
}

export function PhasePill({ phase, transient }: Props) {
  if (transient === "pausing") {
    return (
      <Pill palette="tertiary">
        <Spinner />
        Pausing…
      </Pill>
    );
  }
  if (transient === "resuming") {
    return (
      <Pill palette="primary">
        <Spinner />
        Resuming…
      </Pill>
    );
  }

  switch (phase) {
    case "Running":
      return (
        <Pill palette="primary">
          <PulsingDot />
          Running
        </Pill>
      );
    case "Succeeded":
      return (
        <Pill palette="secondary">
          <FilledIcon name="check_circle" />
          Succeeded
        </Pill>
      );
    case "Failed":
      return (
        <Pill palette="error">
          <FilledIcon name="error" />
          Failed
        </Pill>
      );
    case "Paused":
      return (
        <Pill palette="tertiary">
          <span className="w-1.5 h-1.5 rounded-full bg-tertiary" />
          Paused
        </Pill>
      );
    case "Planning":
      return (
        <Pill palette="muted">
          <Spinner />
          Planning
        </Pill>
      );
    case "Pending":
      return (
        <Pill palette="muted">
          <Spinner />
          Pending
        </Pill>
      );
    default:
      return <Pill palette="muted">Unknown</Pill>;
  }
}

type Palette = "primary" | "secondary" | "tertiary" | "error" | "muted";

const PALETTES: Record<Palette, string> = {
  primary: "border-primary/40 bg-primary/10 text-primary",
  secondary: "border-secondary/40 bg-secondary/10 text-secondary",
  tertiary: "border-tertiary/40 bg-tertiary/10 text-tertiary",
  error: "border-error/40 bg-error/10 text-error",
  muted:
    "border-outline-variant bg-surface-container-high/40 text-on-surface-variant",
};

function Pill({
  palette,
  children,
}: {
  palette: Palette;
  children: React.ReactNode;
}) {
  return (
    <span
      className={`inline-flex items-center gap-1.5 px-2 py-1 rounded border uppercase font-bold text-[10px] whitespace-nowrap ${PALETTES[palette]}`}
    >
      {children}
    </span>
  );
}

function PulsingDot() {
  return (
    <span className="w-1.5 h-1.5 rounded-full bg-primary animate-pulse" />
  );
}

function FilledIcon({ name }: { name: string }) {
  return (
    <span
      className="material-symbols-outlined text-[12px]"
      style={{ fontVariationSettings: "'FILL' 1" }}
    >
      {name}
    </span>
  );
}

function Spinner() {
  // Material Symbols' "progress_activity" rendered with the body
  // animation ring. The animate-spin utility from Tailwind drives it.
  return (
    <span className="material-symbols-outlined text-[12px] animate-spin">
      progress_activity
    </span>
  );
}
