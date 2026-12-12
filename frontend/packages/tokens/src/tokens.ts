export const tokens = {
  // Nine steps kept in lockstep with Tailwind's borderRadius scale. All are 0px
  // (the Facet sharp invariant) except `full`; facet-tailwind maps every step.
  radius: {
    none: "0px",
    sm: "0px",
    DEFAULT: "0px",
    md: "0px",
    lg: "0px",
    xl: "0px",
    "2xl": "0px",
    "3xl": "0px",
    full: "9999px",
  },
  color: {
    brand: {
      DEFAULT: "#FD5E0F",
      hover: "#E54E00",
      button: "#CC4C0C",
      buttonHover: "#B93F00",
      rgb: "253 94 15",
    },
    bg: "#0a0a0a",
    surface: "#0f0f0f",
    line: { DEFAULT: "#1c1c1c", strong: "#242424", hover: "#333333" },
    fg: "#f4f4f4",
    muted: "#8a8a8a",
    mutedStrong: "#5f5f5f",
    pos: "#3ECF8E",
    neg: "#F8836B",
  },
  font: {
    // One-family system: display deliberately aliases the sans stack. The slot
    // stays distinct so `font-display` consumers keep working and a future
    // display face is a one-line change here.
    display: ["Geist", "system-ui", "sans-serif"],
    sans: ["Geist", "system-ui", "sans-serif"],
    mono: ['"JetBrains Mono"', "monospace"],
  },
  fontSize: {
    // 🔑 These four are ALIGNED TO PULSE (27-08-2026). Pulse had been silently
    // overriding display/-0.015em, title-2/-0.005em, caption/1.4 and
    // micro-label/1 in its own tailwind.config, so the shared token disagreed
    // with the app it was derived from and a second consumer rendered headings
    // and micro-labels a hair off. The scale here is now the one Pulse ships.
    // Do not "round" them back — the odd-looking values are the shipped ones.
    "display-lg": ["48px", { lineHeight: "1.05", letterSpacing: "-0.02em" }],
    display: ["36px", { lineHeight: "1.1", letterSpacing: "-0.015em" }],
    "title-1": ["24px", { lineHeight: "1.2", letterSpacing: "-0.01em" }],
    "title-2": ["18px", { lineHeight: "1.3", letterSpacing: "-0.005em" }],
    "title-3": ["14px", { lineHeight: "1.4" }],
    body: ["14px", { lineHeight: "1.5" }],
    caption: ["12px", { lineHeight: "1.4" }],
    "micro-label": ["11px", { lineHeight: "1", letterSpacing: "0.08em" }],
  },
  motion: {
    ease: { apple: "cubic-bezier(0.32, 0.72, 0, 1)" },
    duration: { fast: "150ms", base: "250ms", slow: "400ms", gentle: "600ms" },
  },
} as const;

export type FacetTokens = typeof tokens;
