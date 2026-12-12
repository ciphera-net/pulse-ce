# @ciphera-net/facet-tokens

The **framework-agnostic design tokens** for Facet — Ciphera's sharp design system. This package is the single source of truth for every primitive design decision: colors, typography, type scale, geometry (radius), and motion. Downstream packages derive from it rather than defining their own values:

- [`@ciphera-net/facet-tailwind`](../tailwind) — consumes `tokens` to build the Tailwind CSS preset
- [`@ciphera-net/facet`](../facet) — React component library; uses the CSS custom properties at runtime

**Characteristics:** dark-only palette, brand orange (`#FD5E0F`), radius `0` on every step except `full` (the Facet sharp invariant), a single unified motion easing curve.

---

## Table of Contents

1. [Install](#install)
2. [Token Catalog](#token-catalog)
   - [Radius](#radius)
   - [Color](#color)
   - [Font Families](#font-families)
   - [Type Scale](#type-scale)
   - [Motion](#motion)
3. [JavaScript API](#javascript-api)
4. [CSS Consumption](#css-consumption)
   - [CSS Custom Properties Reference](#css-custom-properties-reference)
5. [Drift-Guard Test](#drift-guard-test)
6. [Build](#build)
7. [Package Exports](#package-exports)

---

## Token Catalog

All tokens live in `src/tokens.ts` and are exported as the `tokens` object (see [JavaScript API](#javascript-api)).

### Radius

Facet enforces sharp geometry across the entire scale. Every Tailwind `borderRadius` step maps to `0px`; `full` is the sole escape hatch for pill/circle shapes.

| Key | Value |
|-----|-------|
| `none` | `0px` |
| `sm` | `0px` |
| `DEFAULT` | `0px` |
| `md` | `0px` |
| `lg` | `0px` |
| `xl` | `0px` |
| `2xl` | `0px` |
| `3xl` | `0px` |
| `full` | `9999px` |

The CSS layer emits only `--facet-radius` (`0px`) and `--facet-radius-full` (`9999px`). The intermediate `0px` steps are only needed by the Tailwind preset's `borderRadius` map; they carry no additional information at the CSS layer.

---

### Color

All colors target a **dark-only** environment.

#### Brand

The Ciphera brand orange and its interaction states.

| Key | Value | Usage |
|-----|-------|-------|
| `brand.DEFAULT` | `#FD5E0F` | Primary accent, links, focus rings |
| `brand.hover` | `#E54E00` | Hover state on accent text/icons |
| `brand.button` | `#CC4C0C` | Default filled button background |
| `brand.buttonHover` | `#B93F00` | Filled button hover background |
| `brand.rgb` | `253 94 15` | Raw RGB channels for `rgba()` composition |

#### Surfaces and Backgrounds

| Key | Value | Usage |
|-----|-------|-------|
| `color.bg` | `#0a0a0a` | Page/app background |
| `color.surface` | `#0f0f0f` | Cards, panels, elevated surfaces |

#### Borders and Lines

| Key | Value | Usage |
|-----|-------|-------|
| `color.line.DEFAULT` | `#1c1c1c` | Default hairline border |
| `color.line.strong` | `#242424` | Slightly more visible dividers |
| `color.line.hover` | `#333333` | Border on interactive element hover |

#### Foreground and Muted Text

| Key | Value | Usage |
|-----|-------|-------|
| `color.fg` | `#f4f4f4` | Primary text |
| `color.muted` | `#8a8a8a` | Secondary/subdued text |
| `color.mutedStrong` | `#5f5f5f` | Disabled state text |

#### Semantic Status Colors

| Key | Value | Usage |
|-----|-------|-------|
| `color.pos` | `#3ECF8E` | Positive / success states (green) |
| `color.neg` | `#F8836B` | Negative / error / destructive states (red-orange) |

---

### Font Families

Each entry is an array in CSS font-stack format, compatible with Tailwind's `fontFamily` config.

| Key | Stack | Role |
|-----|-------|------|
| `font.display` | `Geist, system-ui, sans-serif` | Headings — aliases `font.sans` (one-family system) |
| `font.sans` | `Geist, system-ui, sans-serif` | Body copy, UI text |
| `font.mono` | `"JetBrains Mono", monospace` | Code, data, labels |

---

### Type Scale

Each entry is a `[fontSize, { lineHeight, letterSpacing? }]` tuple — the Tailwind `fontSize` shape. These tuples are consumed directly by `facet-tailwind` and are **not** emitted as CSS custom properties (they are not simple scalar values).

| Key | Size | Line Height | Letter Spacing |
|-----|------|-------------|----------------|
| `display-lg` | `48px` | `1.05` | `-0.02em` |
| `display` | `36px` | `1.1` | `-0.015em` |
| `title-1` | `24px` | `1.2` | `-0.01em` |
| `title-2` | `18px` | `1.3` | `-0.005em` |
| `title-3` | `14px` | `1.4` | — |
| `body` | `14px` | `1.5` | — |
| `caption` | `12px` | `1.4` | — |
| `micro-label` | `11px` | `1` | `0.08em` |

🔑 **Four of these changed in 0.1.1 (27-08-2026) to match Pulse.** `display`
(`-0.02em → -0.015em`), `title-2` (`-0.01em → -0.005em`), `caption`
(`1.45 → 1.4`) and `micro-label` (`1.3 → 1`). Pulse had been overriding all four
in its own `tailwind.config`, so the shared token disagreed with the app the
scale came from and a second consumer rendered headings and micro-labels a hair
off. The odd-looking values are the shipped ones — do not round them back.

---

### Motion

A single easing curve is shared across all animations. Durations are named by pace rather than millisecond value.

#### Easing

| Key | Value |
|-----|-------|
| `motion.ease.apple` | `cubic-bezier(0.32, 0.72, 0, 1)` |

#### Durations

| Key | Value | Typical Use |
|-----|-------|-------------|
| `motion.duration.fast` | `150ms` | Micro-interactions, tooltips appearing |
| `motion.duration.base` | `250ms` | Standard transitions (default) |
| `motion.duration.slow` | `400ms` | Larger layout shifts, slide-ins |
| `motion.duration.gentle` | `600ms` | Ambient animations, breathing effects |

---

## JavaScript API

The package exposes two named exports from its main entry point.

### `tokens`

The full token tree as a deeply `const`-typed object. Import it in any JS/TS environment — Tailwind configs, Node scripts, unit tests, Storybook decorators.

```ts
import { tokens } from '@ciphera-net/facet-tokens'

// Colors
tokens.color.brand.DEFAULT      // "#FD5E0F"
tokens.color.brand.rgb          // "253 94 15"
tokens.color.bg                 // "#0a0a0a"
tokens.color.surface            // "#0f0f0f"
tokens.color.line.DEFAULT       // "#1c1c1c"
tokens.color.fg                 // "#f4f4f4"
tokens.color.muted              // "#8a8a8a"
tokens.color.pos                // "#3ECF8E"
tokens.color.neg                // "#F8836B"

// Radius
tokens.radius.DEFAULT           // "0px"
tokens.radius.full              // "9999px"

// Font families
tokens.font.display             // ['Geist', 'system-ui', 'sans-serif'] — aliases sans
tokens.font.sans                // ['Geist', 'system-ui', 'sans-serif']
tokens.font.mono                // ['"JetBrains Mono"', 'monospace']

// Type scale (Tailwind-shaped tuples)
tokens.fontSize['display-lg']   // ["48px", { lineHeight: "1.05", letterSpacing: "-0.02em" }]
tokens.fontSize.body            // ["14px", { lineHeight: "1.5" }]

// Motion
tokens.motion.ease.apple        // "cubic-bezier(0.32, 0.72, 0, 1)"
tokens.motion.duration.base     // "250ms"
tokens.motion.duration.fast     // "150ms"
```

### `FacetTokens`

The inferred TypeScript type of the `tokens` object, useful when writing functions that accept or spread tokens.

```ts
import type { FacetTokens } from '@ciphera-net/facet-tokens'

function logBrand(t: FacetTokens) {
  console.log(t.color.brand.DEFAULT)
}
```

### `toCssVariables()`

Serializes the token tree into a `:root { … }` CSS custom-property block as a string. Primarily used by the build script that generates `dist/facet-tokens.css`, but can be called directly — for example in a server-side style injection scenario.

```ts
import { toCssVariables } from '@ciphera-net/facet-tokens'

const css = toCssVariables()
// Returns:
// :root {
//   --facet-radius: 0px;
//   --facet-radius-full: 9999px;
//   --facet-bg: #0a0a0a;
//   ... (25 variables total)
// }
```

**What is excluded from `toCssVariables()`:**

- `fontSize` tuples — they are `[size, config]` pairs shaped for Tailwind; there is no meaningful CSS variable equivalent.
- Intermediate `0px` radius steps (`sm`, `md`, `lg`, `xl`, `2xl`, `3xl`) — all identical to `DEFAULT`; only `--facet-radius` and `--facet-radius-full` are emitted.

---

## CSS Consumption

The `./css` subpath export ships a pre-generated stylesheet at `dist/facet-tokens.css`. Import it once at your app's entry point to inject all `--facet-*` custom properties into `:root`.

```ts
// In a Next.js layout, Vite main.tsx, or any bundler entry
import '@ciphera-net/facet-tokens/css'
```

```css
/* Or in a global CSS file */
@import '@ciphera-net/facet-tokens/css';
```

After this import, every `--facet-*` variable is available anywhere in your CSS:

```css
.my-component {
  background-color: var(--facet-surface);
  border: 1px solid var(--facet-line);
  color: var(--facet-fg);
  transition: background-color var(--facet-duration-base) var(--facet-ease-apple);
}

.cta-button {
  background-color: var(--facet-brand-button);
  color: var(--facet-fg);
}

.cta-button:hover {
  background-color: var(--facet-brand-button-hover);
}
```

> **Note for `@ciphera-net/facet` users:** The component library's own `@ciphera-net/facet/styles` import already includes this CSS layer plus the shadcn semantic `:root` palette that the components consume. Direct import of `@ciphera-net/facet-tokens/css` is only needed if you're consuming tokens in a non-component context.

### CSS Custom Properties Reference

The table below lists every variable emitted by `toCssVariables()` and present in `dist/facet-tokens.css` (25 variables total).

| Variable | Value | Category |
|----------|-------|----------|
| `--facet-radius` | `0px` | Radius |
| `--facet-radius-full` | `9999px` | Radius |
| `--facet-bg` | `#0a0a0a` | Color — surface |
| `--facet-surface` | `#0f0f0f` | Color — surface |
| `--facet-line` | `#1c1c1c` | Color — line |
| `--facet-line-strong` | `#242424` | Color — line |
| `--facet-line-hover` | `#333333` | Color — line |
| `--facet-fg` | `#f4f4f4` | Color — text |
| `--facet-muted` | `#8a8a8a` | Color — text |
| `--facet-muted-strong` | `#5f5f5f` | Color — text |
| `--facet-brand` | `#FD5E0F` | Color — brand |
| `--facet-brand-rgb` | `253 94 15` | Color — brand |
| `--facet-brand-hover` | `#E54E00` | Color — brand |
| `--facet-brand-button` | `#CC4C0C` | Color — brand |
| `--facet-brand-button-hover` | `#B93F00` | Color — brand |
| `--facet-pos` | `#3ECF8E` | Color — semantic |
| `--facet-neg` | `#F8836B` | Color — semantic |
| `--facet-font-display` | `Geist, system-ui, sans-serif` | Typography |
| `--facet-font-sans` | `Geist, system-ui, sans-serif` | Typography |
| `--facet-font-mono` | `"JetBrains Mono", monospace` | Typography |
| `--facet-ease-apple` | `cubic-bezier(0.32, 0.72, 0, 1)` | Motion |
| `--facet-duration-fast` | `150ms` | Motion |
| `--facet-duration-base` | `250ms` | Motion |
| `--facet-duration-slow` | `400ms` | Motion |
| `--facet-duration-gentle` | `600ms` | Motion |

Using `--facet-brand-rgb` for alpha composition:

```css
.overlay {
  /* "253 94 15" — space-separated for the rgb() / rgba() modern syntax */
  background-color: rgb(var(--facet-brand-rgb) / 0.15);
}
```

---

## Drift-Guard Test

`test/css.test.ts` contains a **drift-guard assertion** that counts every `--facet-*` variable emitted by `toCssVariables()` and asserts the total is exactly `25`. This prevents silent omissions when a token is added to `tokens.ts` but not wired into `toCssVariables()`.

```ts
it("drift guard: emits exactly the expected number of CSS variables", () => {
  const count = (css.match(/--facet-[a-z-]+:/g) ?? []).length;
  expect(count).toBe(25);
});
```

When adding a new token to `toCssVariables()`, increment the expected count in this test at the same time.

Run the tests:

```bash
npm test
# or, from the workspace root:
npm test --workspace=packages/tokens
```

---

## Build

```bash
npm run build
```

The build runs two steps in sequence:

1. **`tsup`** — compiles `src/index.ts` to `dist/index.js` (ESM), `dist/index.cjs` (CJS), and `dist/index.d.ts` (types), with source maps.
2. **`node ./scripts/build-css.mjs`** — imports the compiled `toCssVariables()` from `dist/index.js` and writes `dist/facet-tokens.css`.

`dist/facet-tokens.css` is therefore always derived from the same `tokens` object that TypeScript consumers import — there is no separate CSS authoring step that can diverge.

Other scripts:

```bash
npm run lint   # tsc --noEmit type-check only
npm test       # vitest run (tokens.test.ts + css.test.ts)
```

---

## Package Exports

```json
{
  ".": {
    "types":   "./dist/index.d.ts",
    "import":  "./dist/index.js",
    "require": "./dist/index.cjs"
  },
  "./css": "./dist/facet-tokens.css"
}
```

| Import path | Resolves to | Use case |
|-------------|-------------|----------|
| `@ciphera-net/facet-tokens` | `dist/index.js` / `dist/index.cjs` | JS/TS token values and `toCssVariables()` |
| `@ciphera-net/facet-tokens/css` | `dist/facet-tokens.css` | CSS custom properties injection |

## License

Copyright (c) 2024-2026 Ciphera BV. Licensed under the GNU Affero General Public License v3.0 only. See [LICENSE](./LICENSE).
