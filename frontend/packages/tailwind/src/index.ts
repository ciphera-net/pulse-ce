import type { Config, ThemeConfig } from "tailwindcss/types/config";
import { tokens } from "@ciphera-net/facet-tokens";

const t = tokens;

/** Facet Tailwind preset. Spread into a consuming app's `presets: [facetPreset]`.
 *  Every borderRadius step maps to 0 (except `full`), so any stray `rounded-*`
 *  utility renders sharp — the token enforces the geometry, not discipline. */
export const facetPreset: Partial<Config> = {
  theme: {
    extend: {
      colors: {
        brand: {
          DEFAULT: t.color.brand.DEFAULT,
          hover: t.color.brand.hover,
          button: t.color.brand.button,
          "button-hover": t.color.brand.buttonHover,
          // Orange as TEXT or an icon: `text-brand-ink`. Themed through facet.css
          // (#FD5E0F in dark, #C2410C in light, where the fill fails 4.5:1 as text).
          // Fills stay on the literal keys, which are never theme-switched.
          ink: "rgb(var(--brand-ink) / <alpha-value>)",
          // ciphera-ui-derived components use `bg-brand-orange*`; literal hex
          // (orange is never theme-switched).
          orange: {
            DEFAULT: t.color.brand.DEFAULT,
            hover: t.color.brand.hover,
            button: t.color.brand.button,
            "button-hover": t.color.brand.buttonHover,
          },
        },
        // shadcn semantic tokens — alpha-capable, resolved from facet.css :root.
        background: "rgb(var(--background) / <alpha-value>)",
        foreground: "rgb(var(--foreground) / <alpha-value>)",
        card: {
          DEFAULT: "rgb(var(--card) / <alpha-value>)",
          foreground: "rgb(var(--card-foreground) / <alpha-value>)",
        },
        popover: {
          DEFAULT: "rgb(var(--popover) / <alpha-value>)",
          foreground: "rgb(var(--popover-foreground) / <alpha-value>)",
        },
        primary: {
          DEFAULT: "rgb(var(--primary) / <alpha-value>)",
          foreground: "rgb(var(--primary-foreground) / <alpha-value>)",
        },
        secondary: {
          DEFAULT: "rgb(var(--secondary) / <alpha-value>)",
          foreground: "rgb(var(--secondary-foreground) / <alpha-value>)",
        },
        muted: {
          DEFAULT: "rgb(var(--muted) / <alpha-value>)",
          foreground: "rgb(var(--muted-foreground) / <alpha-value>)",
        },
        accent: {
          DEFAULT: "rgb(var(--accent) / <alpha-value>)",
          foreground: "rgb(var(--accent-foreground) / <alpha-value>)",
        },
        destructive: {
          DEFAULT: "rgb(var(--destructive) / <alpha-value>)",
          foreground: "rgb(var(--destructive-foreground) / <alpha-value>)",
        },
        border: "rgb(var(--border) / <alpha-value>)",
        input: "rgb(var(--input) / <alpha-value>)",
        ring: "rgb(var(--ring) / <alpha-value>)",
        bg: t.color.bg,
        surface: t.color.surface,
        line: {
          DEFAULT: t.color.line.DEFAULT,
          strong: t.color.line.strong,
          hover: t.color.line.hover,
        },
        fg: t.color.fg,
        pos: t.color.pos,
        neg: t.color.neg,
      },
      borderRadius: {
        none: t.radius.none,
        sm: t.radius.sm,
        DEFAULT: t.radius.DEFAULT,
        md: t.radius.md,
        lg: t.radius.lg,
        xl: t.radius.xl,
        "2xl": t.radius["2xl"],
        "3xl": t.radius["3xl"],
        full: t.radius.full,
      },
      fontFamily: {
        display: t.font.display as unknown as string[],
        sans: t.font.sans as unknown as string[],
        mono: t.font.mono as unknown as string[],
      },
      fontSize: t.fontSize as unknown as ThemeConfig["fontSize"],
      transitionTimingFunction: { apple: t.motion.ease.apple },
      transitionDuration: {
        fast: t.motion.duration.fast,
        base: t.motion.duration.base,
        slow: t.motion.duration.slow,
        gentle: t.motion.duration.gentle,
      },
    },
  },
};

export default facetPreset;
