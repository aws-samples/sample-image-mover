import { NavLink } from "react-router-dom";

/*
 * BottomNav — mobile-only navigation. Hidden on md+ where the
 * TopAppBar's primary nav takes over. Lifted from the mocks; same
 * three nav targets as the desktop bar.
 *
 * Settings is intentionally disabled (PRD §6.1).
 */
export function BottomNav() {
  return (
    <nav className="md:hidden fixed bottom-0 w-full z-50 bg-surface-container border-t border-outline-variant flex justify-around items-center h-16 px-4">
      <BottomNavItem to="/" label="Runs" icon="rocket_launch" />
      <BottomNavItem to="/analytics" label="Analytics" icon="analytics" />
      <BottomNavItem
        to="/settings"
        label="Settings"
        icon="settings"
        disabled
      />
    </nav>
  );
}

function BottomNavItem({
  to,
  label,
  icon,
  disabled = false,
}: {
  to: string;
  label: string;
  icon: string;
  disabled?: boolean;
}) {
  if (disabled) {
    return (
      <span
        aria-disabled="true"
        className="flex flex-col items-center justify-center text-on-surface-variant/40 px-4 py-1 cursor-not-allowed"
      >
        <span className="material-symbols-outlined">{icon}</span>
        <span className="font-label-caps text-label-caps uppercase">
          {label}
        </span>
      </span>
    );
  }
  return (
    <NavLink
      to={to}
      end={to === "/"}
      className={({ isActive }) =>
        [
          "flex flex-col items-center justify-center px-4 py-1 transition-transform duration-200 active:scale-95",
          isActive
            ? "bg-secondary-container text-on-secondary-container rounded-xl"
            : "text-on-surface-variant hover:text-primary",
        ].join(" ")
      }
    >
      <span className="material-symbols-outlined">{icon}</span>
      <span className="font-label-caps text-label-caps uppercase">{label}</span>
    </NavLink>
  );
}
