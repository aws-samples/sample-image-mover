/** @type {import('tailwindcss').Config} */
//
// Color tokens, font stacks, sizes, and spacing are lifted verbatim
// from the user-supplied HTML mocks (see PRD §6.10 — "What we keep
// verbatim from the mocks"). Treat this file as the design-system
// source of truth; do not introduce ad-hoc colors in components.
export default {
  darkMode: "class",
  content: ["./index.html", "./src/**/*.{ts,tsx}"],
  theme: {
    extend: {
      colors: {
        background: "#0b1326",
        surface: "#0b1326",
        "surface-dim": "#0b1326",
        "surface-bright": "#31394d",
        "surface-container-lowest": "#060e20",
        "surface-container-low": "#131b2e",
        "surface-container": "#171f33",
        "surface-container-high": "#222a3d",
        "surface-container-highest": "#2d3449",
        "surface-variant": "#2d3449",

        "on-background": "#dae2fd",
        "on-surface": "#dae2fd",
        "on-surface-variant": "#bdc8d1",
        "inverse-surface": "#dae2fd",
        "inverse-on-surface": "#283044",

        primary: "#8ed5ff",
        "primary-container": "#38bdf8",
        "primary-fixed": "#c4e7ff",
        "primary-fixed-dim": "#7bd0ff",
        "on-primary": "#00354a",
        "on-primary-container": "#004965",
        "on-primary-fixed": "#001e2c",
        "on-primary-fixed-variant": "#004c69",
        "inverse-primary": "#00668a",
        "surface-tint": "#7bd0ff",

        secondary: "#bdc2ff",
        "secondary-container": "#2f3aa3",
        "secondary-fixed": "#e0e0ff",
        "secondary-fixed-dim": "#bdc2ff",
        "on-secondary": "#131e8c",
        "on-secondary-container": "#a8afff",
        "on-secondary-fixed": "#000767",
        "on-secondary-fixed-variant": "#2f3aa3",

        tertiary: "#ffc176",
        "tertiary-container": "#f1a02b",
        "tertiary-fixed": "#ffddb8",
        "tertiary-fixed-dim": "#ffb960",
        "on-tertiary": "#472a00",
        "on-tertiary-container": "#613b00",
        "on-tertiary-fixed": "#2a1700",
        "on-tertiary-fixed-variant": "#653e00",

        error: "#ffb4ab",
        "error-container": "#93000a",
        "on-error": "#690005",
        "on-error-container": "#ffdad6",

        outline: "#87929a",
        "outline-variant": "#3e484f",
      },
      borderRadius: {
        DEFAULT: "0.125rem",
        lg: "0.25rem",
        xl: "0.5rem",
        full: "0.75rem",
      },
      spacing: {
        unit: "4px",
        "stack-default": "12px",
        "stack-compact": "4px",
        "inset-stretch": "12px 16px",
        "container-margin": "16px",
        "inset-squish": "4px 8px",
        gutter: "8px",
      },
      fontFamily: {
        "body-sm": ["Inter", "sans-serif"],
        "body-md": ["Inter", "sans-serif"],
        "label-caps": ["Inter", "sans-serif"],
        "headline-md": ["Geist", "sans-serif"],
        "headline-lg": ["Geist", "sans-serif"],
        "code-sm": ["JetBrains Mono", "monospace"],
        "code-md": ["JetBrains Mono", "monospace"],
      },
      fontSize: {
        "body-sm": ["12px", { lineHeight: "16px", fontWeight: "400" }],
        "body-md": ["14px", { lineHeight: "20px", fontWeight: "400" }],
        "label-caps": [
          "10px",
          { lineHeight: "12px", letterSpacing: "0.05em", fontWeight: "700" },
        ],
        "headline-md": [
          "20px",
          { lineHeight: "28px", letterSpacing: "-0.01em", fontWeight: "600" },
        ],
        "headline-lg": [
          "30px",
          { lineHeight: "36px", letterSpacing: "-0.02em", fontWeight: "600" },
        ],
        "code-sm": [
          "11px",
          { lineHeight: "14px", letterSpacing: "0.02em", fontWeight: "500" },
        ],
        "code-md": ["13px", { lineHeight: "18px", fontWeight: "400" }],
      },
      keyframes: {
        shimmer: {
          "0%": { transform: "translateX(-100%)" },
          "100%": { transform: "translateX(100%)" },
        },
      },
      animation: {
        shimmer: "shimmer 2s infinite",
      },
    },
  },
  plugins: [],
};
