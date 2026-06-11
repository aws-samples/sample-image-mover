import { NavLink } from "react-router-dom";

interface NavItem {
  to: string;
  label: string;
  icon: string;
  disabled?: boolean;
}

const NAV: NavItem[] = [
  { to: "/", label: "Runs", icon: "rocket_launch" },
  { to: "/analytics", label: "Analytics", icon: "analytics" },
  { to: "/settings", label: "Settings", icon: "settings", disabled: true },
];

interface Props {
  liveConnected: boolean;
}

/*
 * TopAppBar — fixed header with the product mark, primary nav, and
 * a Live Connection pill driven by the SSE stream's connected
 * state. Visual treatment lifted from the mocks (PRD §6.10).
 *
 * Settings is disabled in v1 (PRD §6.1: "v1 ships with the nav
 * item disabled to avoid promising behavior we haven't built").
 */
export function TopAppBar({ liveConnected }: Props) {
  return (
    <header className="docked full-width top-0 z-50 bg-surface border-b border-outline-variant shadow-[0_0_12px_0_rgba(56,189,248,0.15)] flex justify-between items-center h-14 px-4 w-full fixed">
      <div className="flex items-center gap-8">
        <div className="flex items-center gap-2">
          <span className="material-symbols-outlined text-primary text-[24px]">
            view_in_ar
          </span>
          <h1 className="font-headline-md text-headline-md font-bold tracking-tight text-on-surface">
            Image Mover
          </h1>
        </div>
        <nav className="hidden md:flex gap-6">
          {NAV.map((item) =>
            item.disabled ? (
              <span
                key={item.to}
                aria-disabled="true"
                title="Coming in v2"
                className="text-on-surface-variant/40 cursor-not-allowed font-label-caps text-label-caps uppercase tracking-wider flex items-center gap-1.5"
              >
                <span className="material-symbols-outlined text-[16px]">
                  {item.icon}
                </span>
                {item.label}
              </span>
            ) : (
              <NavLink
                key={item.to}
                to={item.to}
                className={({ isActive }) =>
                  [
                    "font-label-caps text-label-caps uppercase tracking-wider flex items-center gap-1.5 active:scale-[0.98] transition-all duration-150",
                    isActive
                      ? "text-primary font-bold"
                      : "text-on-surface-variant hover:bg-surface-container-high",
                  ].join(" ")
                }
              >
                <span className="material-symbols-outlined text-[16px]">
                  {item.icon}
                </span>
                {item.label}
              </NavLink>
            ),
          )}
        </nav>
      </div>
      <LivePill connected={liveConnected} />
    </header>
  );
}

function LivePill({ connected }: { connected: boolean }) {
  // The mock used solid primary for the live indicator; we keep that
  // for connected, fall to error palette + no glow for disconnected.
  if (connected) {
    return (
      <div className="flex items-center gap-2 bg-surface-container-high px-2 py-1 rounded border border-outline-variant">
        <span className="w-1.5 h-1.5 rounded-full bg-primary shadow-[0_0_8px_rgba(142,213,255,0.8)]"></span>
        <span className="font-label-caps text-label-caps text-primary uppercase">
          Live Connection
        </span>
      </div>
    );
  }
  return (
    <div className="flex items-center gap-2 bg-surface-container-high px-2 py-1 rounded border border-error/40">
      <span className="w-1.5 h-1.5 rounded-full bg-error"></span>
      <span className="font-label-caps text-label-caps text-error uppercase">
        Reconnecting…
      </span>
    </div>
  );
}
