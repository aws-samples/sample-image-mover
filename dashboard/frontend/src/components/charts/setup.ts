/*
 * One-time Chart.js setup. Imported by every chart component before
 * it renders so the right controllers/scales are registered with
 * the global Chart instance.
 *
 * Tree-shaking is opt-in: only register what we actually use.
 * Forgetting an import here surfaces as a runtime error in dev,
 * which beats shipping a 200 KB everything-included bundle.
 */
import {
  BarController,
  BarElement,
  CategoryScale,
  Chart,
  Filler,
  LineController,
  LineElement,
  LinearScale,
  PointElement,
  TimeScale,
  Tooltip,
} from "chart.js";
import "chartjs-adapter-date-fns";

let registered = false;

export function ensureChartJSRegistered() {
  if (registered) return;
  Chart.register(
    LineController,
    BarController,
    LineElement,
    BarElement,
    PointElement,
    LinearScale,
    CategoryScale,
    TimeScale,
    Filler,
    Tooltip,
  );

  // Shared theme defaults so every chart inherits our color tokens
  // without each component setting them. Operators inspecting a chart
  // don't see "why is this dark? is it a bug?" — the dashboard's dark
  // theme just propagates.
  Chart.defaults.color = "#bdc8d1"; // on-surface-variant
  Chart.defaults.font.family = '"Inter", sans-serif';
  Chart.defaults.font.size = 11;
  Chart.defaults.borderColor = "#3e484f"; // outline-variant
  Chart.defaults.animation = false; // poll-driven; transitions on every tick are noise
  Chart.defaults.plugins.tooltip.backgroundColor = "#171f33"; // surface-container
  Chart.defaults.plugins.tooltip.borderColor = "#3e484f";
  Chart.defaults.plugins.tooltip.borderWidth = 1;
  Chart.defaults.plugins.tooltip.titleColor = "#dae2fd"; // on-surface
  Chart.defaults.plugins.tooltip.bodyColor = "#dae2fd";
  Chart.defaults.plugins.tooltip.padding = 8;
  Chart.defaults.plugins.tooltip.boxPadding = 4;

  registered = true;
}
