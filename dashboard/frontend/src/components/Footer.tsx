import { getConfig } from "@/api/client";
import { useFetch } from "@/api/hooks";

/*
 * Footer — a thin strip at the bottom of every page showing the
 * dashboard version reported by the backend. Two purposes:
 *   1. Operators can confirm what's running ("did the helm upgrade
 *      actually roll out?") without kubectl.
 *   2. "dev" appears for un-stamped local builds so the difference
 *      from a tagged release is obvious.
 *
 * No-op when the config endpoint is unreachable; the misinstall
 * banner above already surfaces that case.
 */
export function Footer() {
  const { data } = useFetch(getConfig, []);
  if (!data) return null;
  return (
    <footer className="mt-8 pb-4 text-[10px] text-on-surface-variant/60 text-center font-label-caps uppercase tracking-widest">
      Image Mover Dashboard · v{data.version}
    </footer>
  );
}
