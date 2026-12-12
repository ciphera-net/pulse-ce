# @ciphera-net/facet-tailwind

The Tailwind CSS preset for Facet — Ciphera's sharp design system. It exposes
every design token from [`@ciphera-net/facet-tokens`](../tokens) as first-class
Tailwind utilities, and is the required companion to the React components in
[`@ciphera-net/facet`](../facet).

---

## How it works

`facetPreset` is a [`Partial<Config>`](https://tailwindcss.com/docs/presets)
object consumed via Tailwind's `presets: [facetPreset]` array (see Usage below).
It carries its own `theme.extend` block internally, so its tokens are **merged
into** your project's theme rather than replacing it: your own `colors`,
`fontFamily`, etc. still resolve normally alongside the Facet tokens.

The preset only _references_ CSS custom properties — it does not emit any
`:root { }` declarations itself. The variable values are supplied at runtime by
`@ciphera-net/facet/styles`, which you import once at your application root.

---

## Usage

### 1. Add the preset to `tailwind.config.ts`

```ts
// tailwind.config.ts
import { facetPreset } from "@ciphera-net/facet-tailwind";
import type { Config } from "tailwindcss";

export default {
  presets: [facetPreset],
  darkMode: "class",
  content: [
    "./app/**/*.{ts,tsx}",
    "./components/**/*.{ts,tsx}",
    // Scan the compiled Facet component package so its class names are included
    "./node_modules/@ciphera-net/facet/dist/**/*.{js,mjs,cjs}",
  ],
} satisfies Config;
```

`facetPreset` is available as both a **named** and **default** export:

```ts
// named (recommended)
import { facetPreset } from "@ciphera-net/facet-tailwind";

// default
import facetPreset from "@ciphera-net/facet-tailwind";
```

### 2. Import the CSS variables at your app root

The shadcn semantic tokens (e.g. `--primary`, `--background`) used by
`facetPreset` are bare channel values (`253 94 15`, not `rgb(253 94 15)`).
They must be declared in `:root` before any component renders. Import the
stylesheet once at the top of your root layout or entry point:

```ts
// app/layout.tsx  (Next.js App Router)
import "@ciphera-net/facet/styles";
```

Without this import the `rgb(var(--primary) / <alpha-value>)` references in
the theme resolve to transparent.

---

## What `facetPreset` configures

### Border radius

Every Tailwind `rounded-*` step is forced to `0px` — **except `full`**, which
stays `9999px`. This is the Facet sharp invariant: any component using a
`rounded-lg`, `rounded-xl`, etc. class automatically renders with square
corners regardless of the step name.

| Key       | Value    | Tailwind utility   |
|-----------|----------|--------------------|
| `none`    | `0px`    | `rounded-none`     |
| `sm`      | `0px`    | `rounded-sm`       |
| `DEFAULT` | `0px`    | `rounded`          |
| `md`      | `0px`    | `rounded-md`       |
| `lg`      | `0px`    | `rounded-lg`       |
| `xl`      | `0px`    | `rounded-xl`       |
| `2xl`     | `0px`    | `rounded-2xl`      |
| `3xl`     | `0px`    | `rounded-3xl`      |
| `full`    | `9999px` | `rounded-full`     |

Use `rounded-full` for avatars, toggle thumbs, spinners, and badge dots —
these are the only elements in the system that are intentionally round.

### Colors

#### Shadcn semantic aliases

These are resolved from the CSS custom properties emitted by
`@ciphera-net/facet/styles`. Because Tailwind receives the value as
`rgb(var(--x) / <alpha-value>)`, opacity modifiers work natively:
`bg-primary/50`, `text-foreground/70`, etc.

| Token key (Tailwind)    | CSS variable(s)                               | Actual value (dark)    |
|-------------------------|-----------------------------------------------|------------------------|
| `background`            | `--background`                                | `10 10 10`             |
| `foreground`            | `--foreground`                                | `244 244 244`          |
| `card`                  | `--card` / `--card-foreground`                | `15 15 15`             |
| `popover`               | `--popover` / `--popover-foreground`          | `15 15 15`             |
| `primary`               | `--primary` / `--primary-foreground`          | `253 94 15`            |
| `secondary`             | `--secondary` / `--secondary-foreground`      | `20 20 20`             |
| `muted`                 | `--muted` / `--muted-foreground`              | `20 20 20`             |
| `accent`                | `--accent` / `--accent-foreground`            | `26 26 26`             |
| `destructive`           | `--destructive` / `--destructive-foreground`  | `248 131 107`          |
| `border`                | `--border`                                    | `28 28 28`             |
| `input`                 | `--input`                                     | `36 36 36`             |
| `ring`                  | `--ring`                                      | `253 94 15`            |

Tokens that have a matching `-foreground` sub-token (`card`, `popover`,
`primary`, `secondary`, `muted`, `accent`, `destructive`) expose it as
`{key}-foreground`:

```html
<div class="bg-card text-card-foreground">…</div>
<span class="bg-destructive/20 text-destructive">Error</span>
```

#### Brand colors

The brand palette is the Ciphera orange. These are **literal hex values**, not
CSS-variable references — they never participate in a theme switch.

| Token key (Tailwind)        | Hex value   | Usage                              |
|-----------------------------|-------------|------------------------------------|
| `brand` / `brand-orange`    | `#FD5E0F`   | Default brand color, icon fills    |
| `brand-hover` / `brand-orange-hover`       | `#E54E00`   | Hover state                        |
| `brand-button` / `brand-orange-button`     | `#CC4C0C`   | Button background                  |
| `brand-button-hover` / `brand-orange-button-hover` | `#B93F00` | Button hover background  |

The `brand-orange-*` aliases exist so that components migrated from
`ciphera-ui` — where the palette was namespaced under `orange` — continue to
compile without changes.

```html
<button class="bg-brand hover:bg-brand-hover">Primary</button>
<!-- identical result via ciphera-ui-derived class names: -->
<button class="bg-brand-orange hover:bg-brand-orange-hover">Primary</button>
```

#### Static surface and status colors

These are fixed hex values, always the same regardless of theme.

| Key | Value | Use |
|---|---|---|
| `brand-ink` | `rgb(var(--brand-ink))`: `#FD5E0F` dark, `#C2410C` light | Orange **text and icons**. Use this, not `text-brand-orange`, for anything read as text: the fill colour is 3.1:1 on white. |

`brand-ink` is the one brand key that follows the theme.

| Token key (Tailwind) | Value       | Purpose                                   |
|----------------------|-------------|-------------------------------------------|
| `bg`                 | `#0a0a0a`   | App background (near-black)               |
| `surface`            | `#0f0f0f`   | Raised surface (cards, panels)            |
| `line`               | `#1c1c1c`   | Default border / divider                  |
| `line-strong`        | `#242424`   | Emphasized border (focus rings, separators)|
| `line-hover`         | `#333333`   | Interactive border on hover               |
| `fg`                 | `#f4f4f4`   | Primary foreground text                   |
| `pos`                | `#3ECF8E`   | Positive / success status                 |
| `neg`                | `#F8836B`   | Negative / error status                   |

```html
<div class="bg-surface border border-line">…</div>
<span class="text-pos">+12%</span>
<span class="text-neg">–3%</span>
```

### Font families

| Key       | Stack                                           | Tailwind utility        |
|-----------|-------------------------------------------------|-------------------------|
| `display` | `Geist`, `system-ui`, `sans-serif` — aliases `sans` | `font-display`      |
| `sans`    | `Geist`, `system-ui`, `sans-serif`              | `font-sans`             |
| `mono`    | `"JetBrains Mono"`, `monospace`                 | `font-mono`             |

These map to the fallback font stacks. In Next.js projects, connect the
`next/font` CSS variables so the locally-loaded font takes precedence:

```ts
// app/layout.tsx
import { Geist, JetBrains_Mono } from "next/font/google";

const geist = Geist({ subsets: ["latin"], variable: "--font-geist-sans" });
const jetbrainsMono = JetBrains_Mono({ subsets: ["latin"], variable: "--font-jetbrains-mono" });

export default function RootLayout({ children }) {
  return (
    <html className={`${geist.variable} ${jetbrainsMono.variable}`}>
      <body>{children}</body>
    </html>
  );
}
```

`@ciphera-net/facet/styles` picks these up via `var(--font-geist-sans)` etc. in its
`:root` declarations.

### Type scale

The type scale is registered as Tailwind `fontSize` utilities. Each step
includes a pre-set `lineHeight` and, where appropriate, a `letterSpacing`.

| Key             | Size   | Line height | Letter spacing | Tailwind utility          |
|-----------------|--------|-------------|----------------|---------------------------|
| `display-lg`    | `48px` | `1.05`      | `-0.02em`      | `text-display-lg`         |
| `display`       | `36px` | `1.1`       | `-0.02em`      | `text-display`            |
| `title-1`       | `24px` | `1.2`       | `-0.01em`      | `text-title-1`            |
| `title-2`       | `18px` | `1.3`       | `-0.01em`      | `text-title-2`            |
| `title-3`       | `14px` | `1.4`       | —              | `text-title-3`            |
| `body`          | `14px` | `1.5`       | —              | `text-body`               |
| `caption`       | `12px` | `1.45`      | —              | `text-caption`            |
| `micro-label`   | `11px` | `1.3`       | `0.08em`       | `text-micro-label`        |

```html
<h1 class="font-display text-display-lg">Dashboard</h1>
<p class="font-sans text-body text-foreground/70">Supporting copy.</p>
<span class="font-mono text-micro-label tracking-[0.08em]">KEY</span>
```

### Motion

#### Easing

| Key     | Value                             | Tailwind utility    |
|---------|-----------------------------------|---------------------|
| `apple` | `cubic-bezier(0.32, 0.72, 0, 1)` | `ease-apple`        |

This is the same curve used by macOS window animations — a fast-out, slow-in
feel appropriate for panels, sheets, and drawers.

The CSS custom property `--ease-apple` (identical value) is declared in
`@ciphera-net/facet/styles` for use in non-Tailwind animation keyframes.

#### Duration

| Key      | Value    | Tailwind utility        |
|----------|----------|-------------------------|
| `fast`   | `150ms`  | `duration-fast`         |
| `base`   | `250ms`  | `duration-base`         |
| `slow`   | `400ms`  | `duration-slow`         |
| `gentle` | `600ms`  | `duration-gentle`       |

```html
<div class="transition-opacity ease-apple duration-base">…</div>
<div class="transition-transform ease-apple duration-gentle">…</div>
```

---

## Pairing with `@ciphera-net/facet/styles`

The preset and the stylesheet are two halves of the same system:

| Layer | Package | What it does |
|-------|---------|-------------|
| **Preset** | `@ciphera-net/facet-tailwind` | Registers Tailwind utilities that reference CSS variables |
| **Stylesheet** | `@ciphera-net/facet/styles` | Declares the `:root { }` custom-property values those utilities resolve to |

Neither is useful without the other. The stylesheet declares bare RGB channel
triplets (e.g. `--primary: 253 94 15`) so that Tailwind's
`rgb(var(--primary) / <alpha-value>)` pattern can apply arbitrary opacity
without needing separate token variants.

If you are building your own theme rather than using the default dark palette,
supply your own `:root` overrides **after** importing the Facet stylesheet:

```css
/* globals.css */
@import "@ciphera-net/facet/styles";

:root {
  /* override individual tokens */
  --primary: 99 102 241;   /* indigo-500 */
  --ring:    99 102 241;
}
```

---

## Customization and overrides

Because `facetPreset` only uses `theme.extend`, your own theme keys coexist
without conflict. Extend further in the same `theme.extend` section:

```ts
// tailwind.config.ts
import { facetPreset } from "@ciphera-net/facet-tailwind";

export default {
  presets: [facetPreset],
  darkMode: "class",
  content: [/* … */],
  theme: {
    extend: {
      // Add project-specific tokens alongside Facet's
      colors: {
        "my-teal": "#0D9488",
      },
      // Override a specific Facet step if you must
      borderRadius: {
        sm: "2px", // restore slight rounding for this project only
      },
    },
  },
};
```

Values in your `theme.extend` that share a key with `facetPreset`'s
`theme.extend` are **merged**, with the consuming app's value winning for any
overlapping key.

---

## Build

```bash
# From the package root
npm run build   # tsup → ESM + CJS + TypeScript declarations

# Type-check only
npm run lint    # tsc --noEmit

# Tests
npm run test    # vitest run
```

`tsup` is configured in `tsup.config.ts` to emit dual-format output (ESM at
`dist/index.js`, CJS at `dist/index.cjs`) plus `dist/index.d.ts` declarations.

The build has a compile-time dependency on `@ciphera-net/facet-tokens`, which
must be built first if you are working in the monorepo. The tokens package
exports the canonical token values that `src/index.ts` imports directly — the
preset is a thin mapping layer, not a second source of truth.

---

## Exports

```ts
// Module: @ciphera-net/facet-tailwind

export const facetPreset: Partial<Config>; // named export
export default facetPreset;                // default export
```

Both resolve to the same object. Use whichever form the rest of your codebase
prefers; `tailwind.config.ts` works identically with either:

```ts
import { facetPreset } from "@ciphera-net/facet-tailwind";   // named
import facetPreset    from "@ciphera-net/facet-tailwind";     // default
```

---

## License

Copyright (c) 2024-2026 Ciphera BV. Licensed under the GNU Affero General Public License v3.0 only. See [LICENSE](./LICENSE).
