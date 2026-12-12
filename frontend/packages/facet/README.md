# @ciphera-net/facet

React component library for **Facet** — Ciphera's sharp design system.

- **Dark by default, light opt-in.** Dark is the bare `:root` palette. `<html class="light">` switches to the light palette, and `<html class="theme-system">` follows the OS setting in pure CSS. Colour must come from the semantic variables so both themes work; see the root README.
- **0 px geometry.** Everything is `rounded-none` by default. Round shapes are reserved for three explicit exceptions: spinners, user avatars, and status dots.
- **Border-driven surfaces, solid pop-ups, no live blur anywhere.** Cards and panels in the page use `bg-card border border-border`, opaque, with no `backdrop-blur` and no see-through fill. Pop-ups (a dialog, a menu, a list, the command palette, a toast, a tooltip) take the `facet-glass` classes: glass from 0.25.7, solid since 0.25.10, because a live blur flickers on macOS in Low Power Mode. See [Glass on a pop-up](#glass-on-a-pop-up).
- **shadcn-native.** Class names such as `bg-primary`, `text-muted-foreground`, and `border-input` resolve against the [`@ciphera-net/facet-tailwind`](../tailwind) preset and the base stylesheet (`@ciphera-net/facet/styles`). Any shadcn-compatible component will compose naturally.
- **Brand orange used scarcely.** `bg-brand-orange` appears only for active states, CTAs, and focus rings — not as a default fill colour. Orange **text or icons** use `text-brand-ink`, which darkens to `#C2410C` in light so it stays readable (4.5:1).
- **Private registry.** Published to GitHub Packages under the `@ciphera-net` scope.

---

## Setup

Three steps are required before any component renders correctly.

### Step 1 — Tailwind preset + content glob

Add `facetPreset` to your `tailwind.config.ts` and include Facet's `dist/` in the content scan so its utility classes are not purged:

```ts
// tailwind.config.ts
import { facetPreset } from '@ciphera-net/facet-tailwind'

export default {
  presets: [facetPreset],
  darkMode: 'class',
  content: [
    './app/**/*.{ts,tsx}',
    './components/**/*.{ts,tsx}',
    './node_modules/@ciphera-net/facet/dist/**/*.{js,mjs,cjs}',
  ],
}
```

The preset registers all Facet-specific utilities (`text-brand-orange`, `bg-neg`, `bg-pos`, etc.) and extends the default Tailwind palette.

Keep the `**` in that glob: since 0.24.0 the ESM build writes one file per source module under `dist/`, so a glob that only matches `dist/*.js` misses most components and Tailwind purges their classes.

### Step 2 — Base stylesheet

Import once at the application root (e.g. `app/layout.tsx` in Next.js). This provides the dark `:root` palette plus the opt-in light palette (`:root.light`, and `:root.theme-system` inside a `prefers-color-scheme: light` query):

```ts
import '@ciphera-net/facet/styles'
```

The stylesheet defines CSS custom properties including `--background`, `--card`, `--primary`, `--primary-foreground`, `--border`, `--input`, `--muted`, `--muted-foreground`, `--accent`, `--destructive`, `--ring`, `--brand-orange`, and more. shadcn-style class names resolve against these variables.

The export is available as both `@ciphera-net/facet/styles` and `@ciphera-net/facet/styles/facet.css`.

Since **0.11.2** it also carries four app-chrome rules that every consumer needs
and each app was otherwise re-inventing (all ported from Pulse, which had them
locally):

| Rule | Why it is here rather than in the app |
|---|---|
| Thin scrollbar (`*`, 6px, `rgba(255,255,255,.08)`) | Without it a consumer shows the native OS bar beside Pulse's whisper-thin one |
| iOS Safari auto-zoom guard | Facet's own controls render at `text-sm` (14px); below 16px iOS zooms on focus and does not zoom back. 16px under `md` only; opt out with `.allow-small-text` |
| `[data-sonner-toaster]` top offset | Facet's `Toaster` pins sonner top-right, where it lands on an app header's action row |
| Command-palette open/close keyframes | See `CommandPalette` — written as CSS because the preset ships no Tailwind plugins |

Since **0.25.7** it also carries the glass classes every pop-up uses ([Glass on a pop-up](#glass-on-a-pop-up)) and their two variables, `--glass-ink` (the colour of the hairline, drawn at 8%: white in dark, near-black in light) and `--glass-popover` (how much of the popover's fill stays: 1 in every theme since 0.25.10, when pop-ups became solid; it was 0.75 in dark and 0.82 in light, and stays for apps that read it).

Since **0.25.9** it also keeps every form field's look when the browser fills it in by itself (a saved password, an address, a one-time code), in every app that loads it: see [A field the browser fills in](#a-field-the-browser-fills-in) and its two variables, `--field-fill` and `--field-ink`.

### Step 3 — Fonts

Facet expects two CSS custom properties to be defined on `<html>`:

| CSS variable | Typeface | Role |
|---|---|---|
| `--font-geist-sans` | Geist | All text — body, UI, headings |
| `--font-jetbrains-mono` | JetBrains Mono | Monospace / code |

Next.js `next/font/google` example:

```ts
// app/layout.tsx
import { Geist, JetBrains_Mono } from 'next/font/google'

const sans = Geist({ subsets: ['latin'], variable: '--font-geist-sans' })
const mono = JetBrains_Mono({ subsets: ['latin'], variable: '--font-jetbrains-mono' })

export default function RootLayout({ children }: { children: React.ReactNode }) {
  return (
    <html className={`${sans.variable} ${mono.variable} dark`}>
      <body>{children}</body>
    </html>
  )
}
```

The `dark` class is required because the token palette is scoped to `.dark` (via `darkMode: 'class'` in the preset).

**Typography rule (updated 18-07-2026).** All text — headings included — is set in **Geist** (Space Grotesk is retired); codes/secrets use **JetBrains Mono** (`font-mono`). Headings differentiate by weight, not by a second family: the base stylesheet gives `h1`/`h2` weight 600 with tightened tracking (`-0.01em`), and weight/tracking utilities override per-heading. The `font-display` utility and `--font-display` variable survive as aliases of the sans stack, so existing opt-ins keep working and a future display face is a token change, not a migration.

**Label rule (12-06-2026).** Kickers, section numbers, and group labels are set in
**JetBrains Mono, 12px, sentence case, normal tracking** — no `uppercase`, no added
letter-spacing (e.g. `01 · Why Ciphera`). Uppercase is reserved for **1–2 word data
labels** (status chips, table column headers — e.g. `LIVE`) at exactly
`tracking-[0.08em]` (the `micro-label` token). Never set sentence-length text in caps.

---

## Quick-start example

```tsx
import '@ciphera-net/facet/styles'
import { Button, Input, StepIndicator, Toaster, toast } from '@ciphera-net/facet'

function SignupCard({ step }: { step: number }) {
  return (
    <>
      <Toaster />
      <div className="space-y-4">
        <StepIndicator total={4} current={step} label="Signup progress" />
        <Input placeholder="you@example.com" type="email" />
        <Button onClick={() => toast.success('Saved')} isLoading={false}>
          Continue
        </Button>
      </div>
    </>
  )
}
```

---

## Bundle shape and React Server Components

Since **0.24.0** the ESM build (`dist/index.js`) emits **one module per source module** plus shared chunks, and `package.json` marks every JavaScript file side-effect free (`"sideEffects": ["*.css"]`). A consumer's bundler can therefore drop every component a page never imports — importing `Button` no longer evaluates `cmdk`, Radix, `sonner` or the auth and app-shell components. The public API is unchanged: import from the package root only (`@ciphera-net/facet`); the export list, the CommonJS build (`dist/index.cjs`, still a single file), the type definitions and `facet.css` are the same as 0.23.0.

Every emitted file starts with `"use client"`: Facet is a client component library.

**Next.js App Router — import Facet from server components through ONE client boundary.** A server component that imports Facet directly makes Next.js reference the package as a whole module, which puts every Facet module back into that page's client JavaScript and undoes the split. Re-export the names your server components use from a single file that starts with `"use client"`, and import from that file in server components (client components keep importing `@ciphera-net/facet` directly):

```ts
// components/facet-boundary.ts
'use client'

export { Button, ArrowRightIcon, CheckIcon } from '@ciphera-net/facet'
```

Measured on pulse-website (Next.js 16): the boundary plus the split build took the homepage from 1.51 MB to 1.01 MB of JavaScript (456 KB → 316 KB gzip) with pixel-identical rendering. Next's `experimental.optimizePackageImports` is **not** a substitute — with Facet listed there, prerendering fails with a React Server Consumer Manifest error.

---

## Geometry and surface rules

These rules are enforced throughout the library and should be followed in any custom components that compose Facet primitives:

| Rule | Detail |
|---|---|
| Default border-radius | `rounded-none` (0 px) on all interactive and container elements |
| Sanctioned round exceptions | `rounded-full` on spinners, user avatars, and status indicator dots only |
| Floating layers (Modal, Toast, menus, lists, tooltips) | One of the three `facet-glass` classes plus a hairline `border`. The class carries the fill, the hairline's colour and the shadow, so add no `bg-*`, `border-<colour>` or `shadow-*` utility beside it (in an app whose utilities load after the base stylesheet, the utility would win). See [Glass on a pop-up](#glass-on-a-pop-up) |
| Surface backgrounds | In the page, opaque: `bg-card`, `bg-background`. No `backdrop-blur` and no see-through fills on cards, panels or page sections |
| No live blur | Nowhere, since 0.25.10: no `backdrop-filter`, no `backdrop-blur-*` or `backdrop-saturate-*` utility, no `backdropFilter` style. On macOS in Low Power Mode a live blur flickers where the page's movement starts and stops, and a headless browser never shows it; `test-css/facet-css.test.ts` fails on one in the stylesheet or a component |
| Form fields with a fill of their own | Name the fill (`[--field-fill:…]`) next to its `bg-*` class, and an ink that is not the foreground (`[--field-ink:…]`), so the field keeps its look when the browser fills it in. See [A field the browser fills in](#a-field-the-browser-fills-in) |
| Brand orange | `bg-brand-orange` for primary CTAs and active indicator fills; `text-brand-orange` for active tab labels, focus accents, and inline links |
| Chrome is **sentence case** | Headings, labels, tabs and buttons capitalise the first word only — "Two-factor authentication", "Add passkey", "Danger zone". Not Title Case. Proper nouns and initialisms keep their case (`2FA`, `TOTP`, `Ciphera`). Title-cased chrome was the single most common violation found in the 08-08-2026 ID audit (finding S-3), because it is invisible until someone reads the whole surface at once |
| No US-vendor recommendations in copy | Component copy that suggests third-party tools must respect the sovereignty order (residency > privacy > security > robustness) — e.g. suggest 2FAS or Aegis for TOTP, never Google Authenticator or Authy |

---

## Glass on a pop-up

Since **0.25.10** every Facet pop-up is **solid**: the theme's popover colour, fully opaque, with no blur, a hairline in the ink's colour at 8%, and a light shadow (Tailwind's `shadow-lg`, to the value). From 0.25.7 to 0.25.9 the fill let the page through at 75 to 82% over a 40 px backdrop blur, and on macOS in Low Power Mode that blur flickered where the page's movement starts and stops: the surface vanished for a frame. The classes kept their names, so no component or app changes. Facet's earlier heavy shadow was drawn for an opaque panel on a dark page; the light one stays. The base stylesheet (`@ciphera-net/facet/styles`) holds three classes, one recipe:

| Class | Use it on | Where the fill sits |
|---|---|---|
| `facet-glass` | A pop-up whose content is Facet's own: Select's list, `UserMenu`, `AppLauncher`, `EntityPicker`, `CommandPalette`, `Toast`, `SessionExpiryWarning`, the settings' confirm dialogs, and the Undo bar of `@ciphera-net/facet-hold` (0.1.3) | On the surface |
| `facet-glass-layer` | A surface that holds the app's content: `Modal`, `SettingsModal`, the `AppShell` phone drawer. Pair it with `relative z-0` unless the surface is already `fixed` with a z-index | On `::before`, behind the content |
| `facet-glass-dark` | `Tooltip` and `InfoTip`, which stay dark in every theme (their text is a fixed light grey) | On the surface |

Why the layer keeps its `::before`: that is where the blur sat, because a filter on an element makes it the containing block of every `position: fixed` descendant (a dialog would draw an app's fixed dropdown list inside its own box). Keeping the fill there changes nothing for the apps that pair the class with `relative z-0`.

Use the classes on a new pop-up in an app too, and never on a card, a panel or a page section. Never add a backdrop blur beside them.

```tsx
<div className="facet-glass fixed z-50 border">…</div>             // a menu
<div className="facet-glass-layer relative z-0 border">…</div>      // a dialog's panel
```

## A field the browser fills in

Since **0.25.9**. When Chrome, Safari or Firefox fill a field by themselves (a saved password, an address, a one-time code), their own stylesheet repaints it with `!important`: Chrome a light blue fill with black text, Safari and Firefox a pale yellow with black text. No rule in a page outranks a browser's `!important`, so the base stylesheet keeps the field's look another way, for every `input`, `textarea` and `select` in the app, whoever draws it:

- the browser's fill is clipped to the letters (`background-clip: text`) and the letters are painted over it in the field's ink, so the field shows what lies behind it (glass and gradients included);
- a field with a fill of its own gets it back as an inset shadow, drawn under the shadows the field already has, so a focus ring stays;
- the caret takes the ink too;
- a year-long transition on `background-color` and `color` keeps the field's own colours under the letters in Chrome and Safari.

The look comes from two variables. Unset, the fill is transparent and the ink is the theme's foreground, which is the look of `Input`, `Textarea`, `InputGroupInput`, `InputGroupTextarea`, `PasswordInput`, `OtpInput` and the captcha's fields: they need nothing. A field with another look names it on itself:

| The field | Name |
|---|---|
| An opaque fill (`bg-card`, `bg-background`, `bg-neutral-800`) | `[--field-fill:rgb(var(--card))]`, `[--field-fill:rgb(var(--background))]`, `[--field-fill:rgb(38_38_38)]` |
| A fill that lets its ground through (`bg-neutral-800/50` on a `bg-card` panel) | The colour it shows on that ground: `[--field-fill:color-mix(in_srgb,rgb(38_38_38)_50%,rgb(var(--card)))]`. Firefox paints its own colour under an inset shadow that is not opaque (measured in Firefox 161), so a half-clear name would show its yellow there |
| An ink that is not the foreground (`text-white`) | `[--field-ink:#fff]` |
| A field that draws its own characters (its own text `text-transparent`, the digits drawn by other elements) | `[--field-ink:transparent] autofill:text-[0px]`: with no ink and no letters, nothing of the browser's colour is left to show |

```tsx
<input className="bg-neutral-800/50 text-white [--field-fill:color-mix(in_srgb,rgb(38_38_38)_50%,rgb(var(--card)))] [--field-ink:#fff]" />
```

A field nobody named shows its ground while filled: close to its look, never the browser's colour. Facet's own fields with a fill of their own (the two-factor code fields in `ProfileSettings`) name it.

What it cannot do, measured with real fills on 08-12-2026 (Chrome 145 and Firefox 161, a saved password filled on load and an address picked from the browser's list, each field compared with the same field typed by hand):

- **Firefox starts no transition for a fill**, so there the outermost pixels of the letters of a field without a fill of its own take a little of its yellow (up to 61 of 255 levels on 2 to 5% of the field's pixels; the field's colour stays within 2 levels). A field with an opaque named fill is exact in Firefox too.
- In Chrome, the same happens to a field that was filled while hidden (`display: none`) and is shown again while still filled.
- Safari's fill could not be run in a test (it fills from the Mac's own Passwords and Contacts); WebKit draws the technique the same way when its autofill colours are applied by hand.
- While Chrome shows a suggestion in a field (the pointer over its list), it draws the suggested text in its own font. A page cannot change that.

---

## Theming

### How shadcn class names resolve

`bg-card`, `text-foreground`, `border-input`, etc. are Tailwind utilities whose colour values are CSS variables set by `@ciphera-net/facet/styles`. The `facetPreset` extends `tailwind.config` with the variable-backed colour tokens so Tailwind generates the right output classes.

### Overriding tokens

Override the CSS variables on `:root` or a scoped element after importing the base stylesheet:

```css
:root {
  --brand-orange: 24 95% 53%;   /* HSL, space-separated — Tailwind format */
  --card: 0 0% 6%;
}
```

Do not override by changing the Tailwind preset; override via CSS variables only.

---

## Accessibility notes

- **`Modal`** — `role="dialog" aria-modal="true"`, focus trap (Tab / Shift+Tab cycle through all focusable children, disabled elements excluded), Escape closes, scroll lock on `document.body`. First focusable child receives focus on open via `requestAnimationFrame`.
- **`StepIndicator`** — `role="progressbar"` with `aria-label`, `aria-valuemin`, `aria-valuemax`, `aria-valuenow`.
- **`Stepper`** — `role="list"` + `role="listitem"` per step; active step gets `aria-current="step"`.
- **`OtpInput`** — `role="group" aria-label="One-time code"`, each cell has `aria-label="Digit N"`, first cell has `autoComplete="one-time-code"` for WebOTP.
- **`KeyDerivationProgress`** — `role="status" aria-live="polite"` so screen readers announce derivation start and completion without interrupting. Under `prefers-reduced-motion` the bar of a wait with no known length stands still.
- **`Toggle`** — `role="switch"` with `aria-checked`; takes `id`, `aria-label`, `aria-labelledby`, `aria-describedby`, and `name` so it can be named like any other form control — point `aria-labelledby` at a visible label when one exists, use `aria-label` when there is none.
- **`Captcha`** — `role="group" aria-label="Security verification"`, `aria-busy` during load/verify, live region for errors. When the initial challenge fetch fails, a Retry action renders inside the error region so the widget never dead-ends. With `start="auto"` (0.25.8) the widget draws nothing while the check runs or once it has passed; a `role="status"` line that only screen readers get says "Security check running", then "Security check passed".
- **`Spinner`** — `role="status" aria-label="Loading"`. Under `prefers-reduced-motion` the ring stops spinning and dims to a static pending indicator.
- **`Tooltip`** — Radix-backed: opens on hover **and** keyboard focus, dismissable with Escape, `role="tooltip"` wired to the trigger via `aria-describedby`; content is portaled so it escapes `overflow` clipping.
- **`InfoTip`** — Radix Popover-backed: the trigger is a real 24px `<button aria-haspopup="dialog" aria-expanded>` labelled `About {title}`; hover/focus opens without stealing focus, click pins and moves focus into the panel so the Learn-more link is keyboard-reachable, Escape and outside-click dismiss, and content is portaled. A hover bridge keeps the panel open while the pointer travels into it. Renders nothing at all without a `definition`.
- **`Select`** — Radix-backed: trigger is `role="combobox"` (`aria-expanded`, `aria-invalid` on error, `aria-describedby` linking the error message), list is `role="listbox"` with `role="option"` items; full keyboard nav + typeahead, Escape/blur to close, selected row marked and check-indicated, disabled trigger unfocusable.
- **`Checkbox`** — `role="checkbox"` with `aria-checked` reporting `"mixed"` when indeterminate; Space/Enter toggle via native button activation; an optional `label` is wired via `aria-labelledby` (and `htmlFor`) so it both names and toggles the control; `disabled` sets the `disabled` attribute and blocks all interaction.
- **`Switcher`** (and its alias **`SegmentedControl`**) — `role="radiogroup"` wrapping `role="radio"` segments with `aria-checked`; selection follows focus (Arrow Left/Up & Right/Down wrap, Home/End jump to ends) and a roving `tabindex` keeps exactly one segment tabbable. Disabled sets `aria-disabled` on the group and `disabled` on every segment. Give the group a name via `aria-label`.
- **`Tabs`** — `role="tablist"` of `role="tab"` buttons with a roving tabindex (only the active tab is tabbable); `ArrowLeft`/`ArrowRight` (plus `Home`/`End`) move selection between enabled tabs and wrap at the ends, `aria-selected` tracks the active tab, disabled tabs are skipped, and the edge caret scroll buttons are `aria-label`led and kept out of the tab order.
- **`Table`** — real `<table>` semantics (table / rowgroup / row / columnheader / rowheader / cell); the `overflow-x-auto` container is `tabIndex={0}` with a `focus-visible` ring so keyboard users can scroll horizontally overflowing tables (scrollable-region-focusable); `TH` sets `scope="col"` in `THead` and `scope="row"` in `TBody`; name the table via `aria-label`/`aria-labelledby` or a `<caption>` child.
- **`RailGrid`** — presentational grid wrapper; renders a plain `<div>` with **no** ARIA grid role (a rail without arrow-key roving must not claim `role="grid"`), forwards `role`/`aria-*` so consumers can opt into `list`/grid semantics, and stays keyboard-transparent (adds no `tabindex` — focus flows straight to interactive tile contents in DOM order).
- **`Banner`** — `role="status"` for `info`/`neutral` (polite) and `role="alert"` for `warning`/`danger` (assertive); the title labels the region via `aria-labelledby`, body copy is linked via `aria-describedby` (omitted when absent), and the optional dismiss control is a native `<button aria-label="Dismiss">` so it sits in focus order and activates on Enter/Space.

---

## Component reference

### Primitives

#### `Button`

```tsx
import { Button, buttonVariants } from '@ciphera-net/facet'
```

Extends `React.ButtonHTMLAttributes<HTMLButtonElement>` via `@radix-ui/react-slot`.

| Prop | Type | Default | Notes |
|---|---|---|---|
| `variant` | `'default' \| 'destructive' \| 'outline' \| 'secondary' \| 'ghost' \| 'link' \| 'chrome'` | `'default'` | CVA variant |
| `size` | `'default' \| 'sm' \| 'lg' \| 'icon' \| 'toolbar' \| 'toolbar-icon'` | `'default'` | `icon` = square `h-9 w-9`; `toolbar` = `h-10`, `toolbar-icon` = square `h-10 w-10` |
| `asChild` | `boolean` | `false` | Renders as the immediate child via Radix Slot |
| `isLoading` | `boolean` | `false` | Injects a `Spinner` before children; disables the button. Has no effect when `asChild=true` |

**`chrome` + `toolbar` are for page-header furniture.** Every established header
control (date pickers, filter buttons, segmented controls) is `h-10` hairline
chrome — `border-input` on `bg-card`, border brightening on hover. A
default-size Button beside them sits 4px short, which is why apps hand-rolled
header buttons before these existed. Rule of thumb: an action that sits in a
page's title row beside chrome controls is `variant="chrome" size="toolbar"`;
`outline` remains the quiet action inside content, forms and marketing.

`buttonVariants` is exported for use with `asChild` patterns or when computing
a class string outside a `<Button>` element — e.g. giving a hand-rolled
composite control (a picker trigger) the exact chrome classes.

```tsx
<Button variant="outline" size="sm">Cancel</Button>
<Button isLoading={submitting}>Submit</Button>
<Button asChild><a href="/dashboard">Dashboard</a></Button>
<Button variant="chrome" size="toolbar">Disable monitoring</Button>
<button className={buttonVariants({ variant: 'chrome', size: 'toolbar-icon' })}>…</button>
```

---

#### `Input`

```tsx
import { Input } from '@ciphera-net/facet'
```

Extends `React.InputHTMLAttributes<HTMLInputElement>`.

| Prop | Type | Notes |
|---|---|---|
| `error` | `string` | When set, applies `border-destructive` ring and renders an error message below the field, linked to the input via `aria-describedby` (merged with any `aria-describedby` you pass) |
| `icon` | `React.ReactNode` | Absolutely-positioned icon on the leading edge; adds `pl-11` to the input |

Since **0.25.12** the field always sits in the same wrapper `<div>`, whatever `error` and `icon` are: `w-full` on its own, `relative w-full` while an icon or an error line shows. The `<input>` therefore stays the same element when the error line comes or goes, and keeps the focus, the caret and the typed text. Before, a field with neither was drawn bare, so the first error line replaced it while a person typed.

A class that sizes the field inside a flex row, such as `flex-1` or `max-w-xs`, belongs on a box around `Input`: on `Input` it sizes the input inside the full-width wrapper. `InputGroupInput` still draws a bare `<input>` as the group's own child, which `InputGroup`'s `:has()` and flex rules need.

Filled in by the browser (a saved email, an address), it keeps its look: transparent, the theme's foreground as ink (base stylesheet, 0.25.9). If you give it a fill with a `bg-*` class, name it too: [A field the browser fills in](#a-field-the-browser-fills-in).

```tsx
<Input placeholder="Email" type="email" icon={<MailIcon className="w-5 h-5" />} />
<Input error="Required" value={email} onChange={...} />
```

---

#### `Textarea`

Standard `<textarea>` with Facet styling applied (`rounded-none`, `border-input`, `focus-visible:ring-1`). Forwards all native textarea attributes. Like `Input`, it keeps its look when the browser fills it in (0.25.9).

```tsx
<Textarea placeholder="Message" rows={4} />
```

---

#### `Card`

```tsx
import {
  Card, CardHeader, CardContent, CardFooter,
  CardHeading, CardTitle, CardDescription,
} from '@ciphera-net/facet'
```

`Card` accepts a `variant` prop:

| `variant` | Appearance |
|---|---|
| `'default'` (default) | `bg-card border border-border` |
| `'accent'` | `bg-neutral-800` outer shell; `CardContent` and `CardFooter` get `bg-card` inset |

Variant context propagates via React context — child parts (`CardHeader`, `CardContent`, `CardFooter`) read it automatically. No need to pass `variant` to each child.

`CardTitle` renders as `<h2>` and accepts a `ref` (useful for moving focus on multi-stage form transitions).

```tsx
<Card>
  <CardHeader>
    <CardHeading>
      <CardTitle>Verify identity</CardTitle>
      <CardDescription>Enter the code sent to your email.</CardDescription>
    </CardHeading>
  </CardHeader>
  <CardContent>…</CardContent>
  <CardFooter>…</CardFooter>
</Card>
```

---

#### `InputGroup`

Composite input wrapper that attaches addons, icon buttons, or helper text to an input or textarea in a single bordered container.

```tsx
import {
  InputGroup, InputGroupAddon, InputGroupButton,
  InputGroupText, InputGroupInput, InputGroupTextarea,
} from '@ciphera-net/facet'
```

`InputGroupAddon` `align` values: `'inline-start'` (default), `'inline-end'`, `'block-start'`, `'block-end'`.

A fill for the whole group goes on `InputGroup` (its `className`), never on `InputGroupInput`: the input stays transparent, so when the browser fills it in, the field keeps showing the group's fill and the addons beside it (0.25.9).

`InputGroupButton` extends `Button` with smaller, ghost-style sizes:

| `size` | Rendered |
|---|---|
| `'xs'` (default) | `h-6 px-2` |
| `'sm'` | `h-8 px-2.5` |
| `'icon-xs'` | `size-6` square |
| `'icon-sm'` | `size-8` square |

The focus ring is placed on the group container (`has-[…:focus-visible]:ring-1`), so only one ring appears regardless of which child is focused.

```tsx
<InputGroup>
  <InputGroupAddon align="inline-start">
    <SearchIcon className="w-4 h-4" />
  </InputGroupAddon>
  <InputGroupInput placeholder="Search…" />
  <InputGroupAddon align="inline-end">
    <InputGroupButton><XIcon /></InputGroupButton>
  </InputGroupAddon>
</InputGroup>
```

---

#### `GridPattern`

Decorative SVG grid overlay. Absolutely positioned, `aria-hidden`, pointer-events disabled.

| Prop | Type | Default |
|---|---|---|
| `width` | `number` | `40` |
| `height` | `number` | `40` |
| `x` | `number` | `-1` |
| `y` | `number` | `-1` |
| `strokeDasharray` | `string` | `"0"` |
| `squares` | `Array<[x: number, y: number]>` | — |

Pass `squares` to fill specific grid cells (used for decorative highlight patterns on landing sections).

```tsx
<div className="relative overflow-hidden">
  <GridPattern squares={[[2, 1], [4, 3]]} className="opacity-30" />
  <div className="relative z-10">…</div>
</div>
```

---

#### `Badge`

Sharp status / role chip — the squared counterpart to a pill. Use for labels such as "Owner", "Current Session", "This device", and auth-method or event tags. (Genuinely circular indicators — status dots, avatars, spinners — are not Badges and keep `rounded-full`.)

| Prop | Type | Notes |
|---|---|---|
| `variant` | `'neutral' \| 'brand' \| 'success' \| 'danger' \| 'warning'` | Default `'neutral'` |
| `size` | `'sm' \| 'md'` | Default `'md'`; `sm` renders `text-[10px]` |
| `className` | `string` | Merged via `cn` |

```tsx
<Badge variant="brand">Owner</Badge>
<Badge variant="success" size="sm">This device</Badge>
```

---

### Settings and data primitives

The 0.4.0 primitives built for the settings redesign — form controls (`Select`, `Checkbox`, `SegmentedControl`), the `Tabs` bar, and the `Table` / `RailGrid` data-and-layout pair.

#### `Select`

```tsx
import { Select, type SelectOption, type SelectOptionGroup } from '@ciphera-net/facet'
```

Accessible select / dropdown built on `@radix-ui/react-select`. The trigger mirrors `Input` — sharp, `border-input`, a single `ring-ring` focus ring, `border-destructive` on error — while the floating list is glass (`facet-glass border`, 0-radius; see [Glass on a pop-up](#glass-on-a-pop-up)). Highlighted rows fill with `bg-accent`; the selected row shows a brand-orange `CheckIcon`. Keyboard navigation, typeahead, and screen-reader wiring (`combobox` → `listbox`/`option`) come from Radix. The menu opens and closes on the house motion curve (`AnimatePresence` around a fade/scale, `duration-fast` timed with `ease-apple`) and honours `prefers-reduced-motion` — reduced motion drops straight to a zero-duration cut instead of skipping the animation library entirely.

| Prop | Type | Notes |
|---|---|---|
| `options` | `SelectOption[]` | `{ value, label, detail?, description?, icon? }`. `detail` renders as muted text beside the label, on its line, in the list only (the trigger and typeahead read the label alone; it is cut with an ellipsis before the label is); `description` renders as a muted second line; `icon` shows in the row and is echoed in the trigger when that option is selected. Pass this **or** `groups`, not both |
| `groups` | `SelectOptionGroup[]` | `{ label, options }` — the same options under headings, for a list long enough that a reader needs landmarks. The heading is a Radix `Select.Label`: not selectable, no value, skipped by keyboard navigation and typeahead |
| `value` | `string` | Controlled selected value. Omit (or empty) to show the `placeholder` |
| `onChange` | `(value: string) => void` | Fired with the chosen option's `value` |
| `placeholder` | `string` | Shown (muted) when nothing is selected |
| `disabled` | `boolean` | Disables the trigger; it will not open |
| `error` | `string` | Renders a destructive message below the trigger and wires `aria-describedby` + `aria-invalid` (merged with any `aria-describedby` you pass) — same contract as `Input` |
| `size` | `'default' \| 'sm'` | `default` = `h-11` (Input parity); `sm` = `h-9` for dense filter rows |
| `name` | `string` | Native form name — Radix renders a hidden input so the value posts |

The ref forwards to the underlying trigger `<button>`. `selectTriggerVariants` is exported for `asChild`/class composition.

```tsx
const timezones: SelectOption[] = [
  { value: 'utc', label: 'UTC', description: 'Coordinated Universal Time' },
  { value: 'cet', label: 'CET', description: 'Central European Time' },
]

<Select
  options={timezones}
  value={tz}
  onChange={setTz}
  placeholder="Select timezone"
  error={touched && !tz ? 'Timezone is required' : undefined}
/>
```

Long lists take `groups` instead. Headings organise the list without joining it — they cannot be selected, and the trigger still finds the chosen option's label without the caller flattening anything:

```tsx
const zones: SelectOptionGroup[] = [
  { label: 'Europe', options: [
    { value: 'Europe/London', label: 'Europe/London (GMT+1)' },
    { value: 'Europe/Brussels', label: 'Europe/Brussels (GMT+2)' },
  ]},
  { label: 'Asia', options: [
    { value: 'Asia/Karachi', label: 'Asia/Karachi (GMT+5)' },
    { value: 'Asia/Tokyo', label: 'Asia/Tokyo (GMT+9)' },
  ]},
]

<Select groups={zones} value={tz} onChange={setTz} placeholder="Select timezone" />
```

---

#### `Checkbox`

Squared tri-state checkbox — a `role="checkbox"` button, never a native `<input>` or Radix. The `size-4`, `rounded-none`, `border-input` box sits on a transparent surface; the checked and indeterminate states fill with `bg-primary` and a white mark (the control-state accent, the same `bg-primary` used for `Toggle`-on). Fully controlled — `onChange` fires the intent and the parent owns the next value.

| Prop | Type | Notes |
|---|---|---|
| `checked` | `boolean` | Required. Drives `aria-checked` (unless `indeterminate`) and the filled state |
| `onChange` | `() => void` | Required. Fires on click, Space, Enter, or label click when not disabled |
| `indeterminate` | `boolean` | Default `false`. Renders the "mixed" bar mark and reports `aria-checked="mixed"` |
| `label` | `React.ReactNode` | Optional clickable label to the right (`text-sm`); names the control via `aria-labelledby` |
| `id` | `string` | Id for the control; a stable one is generated via `useId` when omitted |
| `disabled` | `boolean` | Default `false`. Sets the `disabled` attribute, dims to `opacity-50`, blocks interaction |
| `className` | `string` | Merged onto the box element via `cn` |

Space and Enter toggle through native `<button>` activation (no redundant key handler); `aria-checked` is `"mixed"` while `indeterminate`, otherwise the boolean `checked`.

The box sits on the label's **first line** (0.25.1): a label that wraps, or carries a description under its title, keeps the box beside the title rather than centred between the lines. A one-line label renders exactly as before.

```tsx
// Basic labelled checkbox
<Checkbox
  checked={agreed}
  onChange={() => setAgreed((v) => !v)}
  label="I accept the terms"
/>

// Tri-state "select all" driven by its children
<Checkbox
  checked={allSelected}
  indeterminate={someSelected && !allSelected}
  onChange={toggleAll}
  label="Select all"
/>
```

---

#### `Switcher`

Single-select control for "show me this view": a squared `radiogroup` of segments on a hairline track, with **one** selected surface that **glides** between segments on `duration-base` / `ease-apple`. At rest it is the segmented control the estate already used; the surface is a **neutral** accent (`bg-accent` + hairline), never brand orange — selection is a control state, not an accent moment (owner ruling, switcher round 06-09-2026: "C0 · Neutral"). Chosen for every Pulse switcher: the seven dashboard dimension cards, the Search period and views, Journeys, the Funnel modal.

The thumb is measured from the selected segment, so labels of any width glide correctly; a `ResizeObserver` re-measures on reflow. The first placement is not animated (a thumb sliding in from the left edge on mount reads as a glitch), and `prefers-reduced-motion` turns the glide into a cut. Selection follows focus with a roving `tabindex`.

| Prop | Type | Default | Notes |
|---|---|---|---|
| `options` | `{ value: string; label: React.ReactNode }[]` | — | Required; segments left → right |
| `value` | `string` | — | Required; must match one option's `value` (no match hides the thumb) |
| `onChange` | `(value: string) => void` | — | Required; fired on click and keyboard move |
| `size` | `'default' \| 'sm'` | `'default'` | `default` = `h-8`, `sm` = `h-7` (card headers) |
| `disabled` | `boolean` | `false` | Disables every segment; nothing is tabbable |
| `tone` | `'neutral' \| 'solid'` | `'neutral'` | `neutral` = accent surface + hairline (selection as a control state); `solid` = brand-orange thumb, dark label (`text-primary-foreground`) — the Pulse dashboard's dimension cards (owner pick "C4 · Solid", 06-09-2026) |
| `className` | `string` | — | Merged onto the track via `cn` |

Also accepts the rest of `React.HTMLAttributes<HTMLDivElement>` (pass `aria-label` to name the group). Keyboard: `ArrowRight`/`ArrowDown` next, `ArrowLeft`/`ArrowUp` previous (both wrap), `Home`/`End` first/last. The thumb carries `data-facet-switcher-thumb` and `data-tone` for tests and probes. `SegmentedControl` (the alias) is always `neutral`.

```tsx
import { Switcher } from '@ciphera-net/facet'

<Switcher
  aria-label="Referrers view"
  size="sm"
  options={[
    { value: 'referrers', label: 'Referrers' },
    { value: 'channels', label: 'Channels' },
  ]}
  value={view}
  onChange={setView}
/>
```

---

#### `SegmentedControl`

**Alias of [`Switcher`](#switcher) since 0.15.0** — same API, same look at rest; the selected surface now glides. Kept so no consumer breaks; new code imports `Switcher`.

---

#### `Tabs`

Horizontal tab bar. The active tab is `text-brand-orange` with a 2px orange underline; inactive tabs are `text-muted-foreground` with a `text-foreground` hover. When the tabs overflow their container the strip scrolls horizontally with edge-fade masks and caret nudge buttons that appear only on the side that actually hides content. Controlled via `value` + `onChange`.

| Prop | Type | Notes |
|---|---|---|
| `items` | `TabItem[]` | `{ id, label, badge?, disabled? }`; `badge` renders as a neutral `Badge`, `disabled` tabs are inert and skipped by keyboard nav |
| `value` | `string` | `id` of the active tab (controlled) |
| `onChange` | `(id: string) => void` | Fired on click or arrow-key selection |
| `aria-label` | `string` | Accessible name for the tablist |
| `className` | `string` | Merged via `cn` onto the wrapper |

Also accepts the rest of `HTMLAttributes<HTMLDivElement>` on the wrapper `div`, and forwards its `ref` there.

```tsx
import { Tabs } from '@ciphera-net/facet'

<Tabs
  aria-label="Workspace settings"
  value={tab}
  onChange={setTab}
  items={[
    { id: 'general', label: 'General' },
    { id: 'members', label: 'Members', badge: 12 },
    { id: 'billing', label: 'Billing' },
  ]}
/>
```

---

#### `Table`

```tsx
import { Table, THead, TBody, TR, TH, TD } from '@ciphera-net/facet'
```

Presentational ruled-table primitives — the Facet "RuledTable" idiom: hairline border, 0-radius, no zebra, no lift, hover brightens the row. Pure styling contract with **no** sort/filter/selection logic; compose the parts like a native `<table>`. The `<table>` is wrapped in an `overflow-x-auto` container that is itself keyboard-focusable so wide tables stay scrollable without a mouse.

`Table` props (extends the native `<table>` attributes; `ref` → `HTMLTableElement`):

| Prop | Type | Notes |
|---|---|---|
| `containerClassName` | `string` | Classes for the outer `overflow-x-auto` scroll box (e.g. `max-h-*`) |
| `className` | `string` | Merged onto the inner `<table>` |
| `aria-label` / `aria-labelledby` | `string` | Names the table for assistive tech; or render a `<caption>` as the first child |

`TH` / `TD` props (extend the native `<th>` / `<td>` attributes; `ref` → `HTMLTableCellElement`):

| Prop | Type | Notes |
|---|---|---|
| `numeric` | `boolean` | Right-aligns the cell and switches to mono `tabular-nums` so figures line up |
| `scope` *(TH only)* | `'col' \| 'row'` | Defaults to `col` inside `THead`, `row` inside `TBody`; override as needed |

`TH` renders the micro-label column cap (11px Geist semibold, uppercase, 0.08em tracking, hairline underline — mono is reserved for code/raw data, not labels, as of 0.4.1) inside `THead`, and a plain medium-weight row header inside `TBody` — the head/body variant is resolved automatically via context, so bare rows and cells dropped straight under `Table` render as body content.

```tsx
<Table aria-label="Invoices">
  <THead>
    <TR>
      <TH>Invoice</TH>
      <TH>Status</TH>
      <TH numeric>Amount</TH>
    </TR>
  </THead>
  <TBody>
    <TR>
      <TD>INV-0007</TD>
      <TD><Badge variant="success">Paid</Badge></TD>
      <TD numeric>€49.00</TD>
    </TR>
    <TR>
      <TD>INV-0008</TD>
      <TD><Badge>Open</Badge></TD>
      <TD numeric>€12.50</TD>
    </TR>
  </TBody>
</Table>
```

---

#### `RailGrid`

```tsx
import { RailGrid, RailGridTile } from '@ciphera-net/facet'
```

The signature Facet grid-rail — a bordered CSS grid whose tiles are separated by a single-pixel `gap-px`. The container paints `bg-border` behind that gap, so the surface bleeds through between tiles as 1px hairlines: one grid draws every internal divider, with no per-tile borders and no doubled 2px seams. Tiles must paint an opaque surface (`bg-card`) for the hairlines to read — use `RailGridTile` for the default tile or set `bg-card` yourself. Pure presentational: it renders a plain `<div>`, forwards all attributes, and sets no ARIA grid role (a layout rail without arrow-key roving must not claim `role="grid"`); pass `role`/`aria-*` to mark the container up as a `list` etc. yourself.

| Prop | Type | Default | Notes |
|---|---|---|---|
| `minTileWidth` | `number` | `180` | Min tile width in px for a responsive `repeat(auto-fill, minmax(Xpx, 1fr))` track. Ignored when `columns` is set. Applied via inline `style` |
| `columns` | `number` | — | Fixed column count. Overrides `minTileWidth` → `repeat(columns, minmax(0, 1fr))` |
| `className` | `string` | — | Merged via `cn` |
| …rest | `React.HTMLAttributes<HTMLDivElement>` | — | Forwarded to the `<div>` (incl. `style`, which spreads last so an explicit `gridTemplateColumns` still wins) |

`RailGridTile` is the convenience child: `bg-card p-4` with `className` passthrough and a forwarded ref (`RailGridTileProps = React.HTMLAttributes<HTMLDivElement>`).

```tsx
<RailGrid minTileWidth={200}>
  {stats.map((s) => (
    <RailGridTile key={s.label}>
      <div className="font-mono text-2xl">{s.value}</div>
      <div className="text-[11px] uppercase tracking-[0.08em] text-muted-foreground">{s.label}</div>
    </RailGridTile>
  ))}
</RailGrid>

// Fixed column count instead of auto-fill:
<RailGrid columns={4} role="list" aria-label="Trusted devices">
  {devices.map((d) => <RailGridTile role="listitem" key={d.id}>{d.name}</RailGridTile>)}
</RailGrid>
```

---

### Feedback and overlay

#### `Spinner`

One of the three sanctioned `rounded-full` exceptions. Renders as `role="status" aria-label="Loading"`.

| `size` | Dimensions |
|---|---|
| `'sm'` | `w-4 h-4 border-2` |
| `'md'` (default) | `w-6 h-6 border-2` |
| `'lg'` | `w-8 h-8 border-4` |

Accepts all `HTMLAttributes<HTMLDivElement>` in addition to `size`.

```tsx
<Spinner size="lg" />
```

---

#### `LoadingOverlay`

Full-screen opaque overlay with a centred logo + spinner. Rendered into `document.body` via `createPortal` by default.

| Prop | Type | Default |
|---|---|---|
| `logoSrc` | `string` | `"/ciphera_icon_no_margins.png"` |
| `title` | `ReactNode` | `"Ciphera"` |
| `portal` | `boolean` | `true` |

Set `portal={false}` to render inline (useful in Storybook or test environments).

```tsx
{initialising && <LoadingOverlay logoSrc={cdnUrl('/icon.png')} title="App" />}
```

---

#### `Modal`

Animated dialog with focus trap, scroll lock, Escape-to-close, and a dark opaque backdrop (no blur). The panel is glass on a layer of its own (`facet-glass-layer`, since 0.25.7), so a `position: fixed` control inside it still positions against the viewport. The backdrop fades on `TIMING` (the default tween); the panel scales and slides in and out on `SPRING` (the underdamped house spring) — the panel is the thing being judged, so it gets the springier, more tactile motion while the backdrop is a plain fade. The `title` renders as the dialog's `h3` in `font-semibold`, matching heading weight elsewhere in the system (never `font-bold`), and names the dialog through `aria-labelledby`. Since 0.25.3 a node title (an icon before the words) gets the same `h3` and the same name as a string; build it from phrasing content (a `span`), since it sits inside the heading.

| Prop | Type | Default | Notes |
|---|---|---|---|
| `isOpen` | `boolean` | — | Required |
| `onClose` | `() => void` | — | Required |
| `title` | `React.ReactNode` | — | Drawn in the dialog's `h3`, whose auto-generated `id` is the dialog's `aria-labelledby` (a string or a node) |
| `children` | `React.ReactNode` | — | Required |
| `className` | `string` | — | Applied to the modal content panel |
| `showCloseButton` | `boolean` | `true` | Renders an X button in the header |
| `aria-describedby` | `string` | — | Forwarded onto the `role="dialog"` element; point it at a description paragraph inside the modal |

```tsx
<Modal isOpen={open} onClose={() => setOpen(false)} title="Confirm action">
  <p className="text-sm text-muted-foreground">This cannot be undone.</p>
  <div className="flex justify-end gap-3 mt-6">
    <Button variant="ghost" onClick={() => setOpen(false)}>Cancel</Button>
    <Button variant="destructive" onClick={handleConfirm}>Delete</Button>
  </div>
</Modal>
```

---

#### `Toggle`

Switch affordance. Renders as `role="switch"` with `aria-checked`.

| Prop | Type | Notes |
|---|---|---|
| `checked` | `boolean` | Required |
| `onChange` | `() => void` | Required; called on click when not disabled |
| `className` | `string` | — |
| `disabled` | `boolean` | — |
| `id` | `string` | Placed on the underlying switch `<button>` |
| `aria-label` | `string` | Accessible name when there's no visible label to point at |
| `aria-labelledby` | `string` | Id of the element that labels the switch — prefer this when a visible label exists |
| `aria-describedby` | `string` | Id of the element that describes the switch (supplementary help text) |
| `name` | `string` | Native form field name, forwarded onto the button element |

A switch needs an accessible name from somewhere: point `aria-labelledby` at a visible label when one exists, fall back to `aria-label` when it doesn't — an unnamed switch announces only "switch" to a screen reader.

```tsx
<Toggle checked={enabled} onChange={() => setEnabled(v => !v)} />

<span id="dark-mode-label">Dark mode</span>
<Toggle checked={dark} onChange={() => setDark(v => !v)} aria-labelledby="dark-mode-label" />
```

---

#### `Toaster`

Mount once at the application root. Thin wrapper over Sonner's `<Toaster>` with transparent toast containers (Facet `Toast` handles its own styling).

```tsx
// app/layout.tsx
import { Toaster } from '@ciphera-net/facet'

export default function RootLayout({ children }) {
  return (
    <html className="dark">
      <body>
        {children}
        <Toaster />
      </body>
    </html>
  )
}
```

---

#### `toast`

Imperative toast API. Wraps Sonner's `toast.custom` with Facet's `Toast` component. Accent stripe colour and icon are set automatically per type. Since 0.25.4 a `success` toast draws its stripe and check in the app's own `primary` token (`bg-primary`, `text-primary`; it was a fixed green), so each app's success toast takes its own primary colour. `error`, `warning` and `info` keep literal red, amber and blue; `loading` is neutral.

```ts
import { toast } from '@ciphera-net/facet'

toast('Neutral message')
toast.success('File saved')
toast.error('Upload failed')
toast.warning('Session expires in 2 minutes')
toast.info('New version available')
toast.loading('Processing…')
toast.message('Same as the base call')

// Promise variant — shows loading, then resolves to success/error
toast.promise(fetchData(), {
  loading: 'Fetching…',
  success: (data) => `Loaded ${data.count} items`,
  error: 'Failed to fetch',
})

toast.dismiss(id)
toast.custom(…)   // raw Sonner escape hatch
```

All methods accept an optional second argument of type `ExternalToast` (Sonner's options type) for `duration`, `id`, `description`, etc.

---

#### `Toast`

The presentational toast component used internally by `toast.*`. Exported for use in custom Sonner integrations.

| Prop | Type | Notes |
|---|---|---|
| `t` | `string \| number` | Sonner toast ID — required for dismiss |
| `title` | `string \| ReactNode \| (() => ReactNode)` | — |
| `description` | `string \| ReactNode \| (() => ReactNode)` | Optional subtitle |
| `type` | `'success' \| 'error' \| 'info' \| 'warning' \| 'loading'` | Default `'info'`. `success` uses the `primary` token for its stripe and icon |

---

#### `Banner`

Persistent inline alert — the resting-surface counterpart to the transient `toast`. Use it for messages that must stay on the page (payment trouble, webhook delivery failures, zero-knowledge notices, onboarding prompts). Sharp Facet grammar: `rounded-none`, a 1px hairline border, an alpha-wash surface per tone, and a leading Phosphor icon. `info`/`neutral` announce politely (`role="status"`); `warning`/`danger` interrupt (`role="alert"`).

| Prop | Type | Default | Notes |
|---|---|---|---|
| `tone` | `'info' \| 'warning' \| 'danger' \| 'neutral'` | `'info'` | Drives surface wash, hairline border, icon, and ARIA role. `info` = brand-orange, `danger` = `destructive` coral, `warning` = amber, `neutral` = faint white wash — never a blue "info" hue |
| `title` | `React.ReactNode` | — | Required. `text-sm font-medium`; labels the region via `aria-labelledby` |
| `children` | `React.ReactNode` | — | Optional supporting copy under the title (`text-sm text-muted-foreground`); linked via `aria-describedby` |
| `action` | `React.ReactNode` | — | Right-aligned slot for an action (e.g. a `<Button>`) |
| `onDismiss` | `() => void` | — | When provided, renders a trailing `XIcon` dismiss button (`aria-label="Dismiss"`) wired to this handler |

Extends `Omit<React.HTMLAttributes<HTMLDivElement>, 'title'>` (the native `title` attribute is replaced by the `ReactNode` prop) and forwards a `ref` to the container.

```tsx
import { Banner, Button } from '@ciphera-net/facet'

<Banner
  tone="danger"
  title="Payment failed"
  action={<Button size="sm" variant="outline">Update card</Button>}
  onDismiss={() => setShown(false)}
>
  We couldn't charge your card. Update it to keep your subscription active.
</Banner>
```

---

#### `Tooltip`

Standardized hover/focus tooltip — a sharp, dark, bordered, elevated surface (no arrow). Built on `@radix-ui/react-tooltip`, so it opens on hover **and** keyboard focus, dismisses on Escape, wires `role="tooltip"` to the trigger via `aria-describedby`, auto-flips near viewport edges, and portals out of `overflow`/z-index clipping. Use this instead of hand-rolled tooltips.

| Prop | Type | Notes |
|---|---|---|
| `content` | `ReactNode` | Tooltip body. Empty/nullish → renders the trigger only |
| `children` | `ReactNode` | The trigger element |
| `side` | `'top' \| 'right' \| 'bottom' \| 'left'` | Default `'top'` |
| `align` | `'start' \| 'center' \| 'end'` | Default `'center'` |
| `delayDuration` | `number` | Open delay in ms. Default `200` |
| `sideOffset` | `number` | Default `6` |
| `asChild` | `boolean` | Trigger renders as its child via Radix Slot. Default `true` |
| `disabled` | `boolean` | Skip the tooltip; render the trigger alone |
| `className` | `string` | Override classes on the content surface |

```tsx
<Tooltip content="A seat is any developer reviewed this billing period.">
  <button aria-label="What is a seat?"><Info /></button>
</Tooltip>
```

The content surface class is also exported as `tooltipContentClassName` for advanced composition.

---

#### `InfoTip`

The metric info layer's one affordance: a quiet ⓘ glyph whose panel says what a number actually counts. A **popover**, not a tooltip — the panel can hold a "Learn more →" link, so it gets focus management, Escape, outside-click dismissal and a hover bridge (`@radix-ui/react-popover`). **One anatomy, always**: title, definition, the worked example when there is one, and the footer when the term is published — hover and click render exactly the same panel. They differ only in behaviour: hover/focus opens after the standard 200 ms delay without stealing focus, while click/tap **pins**, moving focus into the panel so the link is keyboard-reachable and keeping it open once the pointer leaves. Only one InfoTip is open at a time, module-wide. Collision-aware: flips and clamps at viewport edges with 8px padding.

Placement grammar (the estate rule this component serves): an InfoTip explains **the thing it sits beside**, and each one on a page must say something different. It belongs beside a surface's own name — a chart toolbar's active-metric label, a card's dimension, a panel header, a provenance term — never on repeated value rows (rows carry their sentence via `aria-describedby` instead), and never where it would repeat a neighbour: several glyphs on one screen resolving to the same sentence is the failure mode to avoid.

| Prop | Type | Notes |
|---|---|---|
| `definition` | `ReactNode` | **The registry gate**: nullish/empty renders nothing at all — a glyph must never promise a sentence that doesn't exist |
| `title` | `string` | Term title — always shown when given |
| `example` | `ReactNode` | Worked-example inset. Server-supplied values only — omit when a value is unmeasured, never fabricate |
| `learnMoreHref` | `string` | Documentation anchor. Footer renders only when present — never a dead link |
| `side` / `align` | Radix placement | Defaults `'bottom'` / `'start'` |
| `sideOffset` | `number` | Default `7` |
| `openDelay` | `number` | Hover-open delay in ms. Default `200` |
| `glyphSize` | `number` | Icon px (default `14`); the hit target stays 24px regardless |
| `className` / `glyphClassName` | `string` | Overrides for panel / glyph |
| `aria-label` | `string` | Default `` `About ${title}` ``, or `"What this counts"` when no `title` is given |

```tsx
<InfoTip
  title="Bounce rate"
  definition="Share of sessions that saw exactly one page. Deltas are percentage points."
  example={<><b>83%</b> — 256 of 309 sessions saw exactly one page</>}
  learnMoreHref="https://help.ciphera.net/docs/pulse/dashboard#bounce-rate"
/>
```

Keyboard: Tab focuses the glyph and opens the transient panel; a further Tab moves into the panel and reaches the footer link without dismissing it; Escape closes and returns focus to the glyph. Pressing the glyph again closes — it is a toggle, not a one-way open.

**Colour rule.** The glyph rests in a neutral (`neutral-400`, `bold` weight at 14px) and takes brand orange only on **hover and keyboard focus**. In this estate orange marks the thing you are on — the selected metric, the active tab — so permanent furniture in the accent would spend that meaning on an element nobody chose. Visibility comes from weight instead, which is what the eye catches at this size. An enforced test fails if the resting classes mention the accent, or if focus loses it.

The panel and glyph surface classes are exported as `infoTipPanelClassName` / `infoTipGlyphClassName` for invariant tests and advanced composition.

---

### Auth UI

These components are **protocol-agnostic**. They contain no SRP, OPAQUE, or other cryptographic logic. All authentication protocol work is owned by the page or the application layer — components only render the affordance and fire callbacks.

---

#### `PasswordInput`

Extends `InputProps` (omits `type` and `icon` — both are fixed internally). Renders a password field with a leading lock icon and a trailing show/hide toggle.

| Prop | Type | Notes |
|---|---|---|
| `label` | `string` | Optional visible label above the field |
| `required` | `boolean` | Shows `(Required)` in brand-orange next to the label |
| `error` | `string` | Passed through to `Input` |
| All other `Input` props | — | Forwarded via ref |

```tsx
<PasswordInput
  label="Password"
  required
  placeholder="Min. 12 characters"
  value={password}
  onChange={(e) => setPassword(e.target.value)}
  error={errors.password}
/>
```

---

#### `PasswordStrengthBar`

Client-side password strength indicator. Renders four segmented bar fills and a label. Returns `null` when `password` is empty.

| Prop | Type |
|---|---|
| `password` | `string` |

Strength levels (`StrengthLevel`): `'weak'` (1 segment, `bg-neg`) | `'fair'` (2, amber) | `'good'` (3, `bg-pos`) | `'strong'` (4, `bg-pos`).

Scoring factors: length tiers (12 / 16 / 24 chars), lowercase, uppercase, digits, special characters. Common patterns (repeating chars, keyboard sequences, dictionary words like `password`) subtract 2 points. Passwords under 8 chars are capped at `'weak'`.

```tsx
<PasswordInput value={pw} onChange={(e) => setPw(e.target.value)} />
<PasswordStrengthBar password={pw} />
```

---

#### `KeyDerivationProgress`

Narrow progress bar shown during multi-second key derivation (PBKDF2, OPAQUE, or similar). The page owns the crypto work and optionally drives the `progress` prop. `role="status" aria-live="polite"` ensures screen readers announce the wait.

| Prop | Type | Default | Notes |
|---|---|---|---|
| `label` | `string` | `"Deriving vault key"` | Left caption |
| `hint` | `string` | — | Right-aligned caption (e.g. `"~1.4s"`) |
| `progress` | `number` | — | `0..1`. Omit for a wait with no known length (a sliding bar) |
| `className` | `string` | — | — |

**The captions are set in the text type (since 0.25.8).** They name a wait ("Creating your encryption keys", "a few seconds"), so they are words and take the sans face at 12 px in the muted colour. Until 0.25.8 they were 10 px mono, which read as a second font on every page that shows the bar. Mono stays for code.

**The bar of a wait with no known length slides (since 0.25.8).** A piece two fifths of the track wide travels along it, where it used to pulse in place. The class is `facet-progress-slide`; its keyframes are in the base stylesheet (`@ciphera-net/facet/styles`), so the bar moves in every consumer whatever its Tailwind build holds, and it stands still under `prefers-reduced-motion`. A consumer that does not load the base stylesheet gets a still bar.

```tsx
// Indeterminate (show while async work is in flight with no progress signal)
<KeyDerivationProgress label="Deriving vault key" hint="~1.4s" />

// Determinate (when you can track incremental progress)
<KeyDerivationProgress label="Processing" progress={pct} />
```

---

#### `StepIndicator`

Compact dot/pill progress bar. Active step is a wide orange bar (`w-6`); completed steps are dimmed orange dots (`w-1.5 bg-brand-orange/60`); upcoming steps are muted (`w-1.5 bg-neutral-700`). `role="progressbar"` with full ARIA attributes.

| Prop | Type | Default |
|---|---|---|
| `total` | `number` | Required |
| `current` | `number` | Required (0-based index) |
| `label` | `string` | `"Step progress"` |
| `className` | `string` | — |

```tsx
<StepIndicator total={5} current={2} label="Registration progress" />
```

---

#### `Stepper`

Labeled, bordered step rail. Steps are rendered in a horizontal flex row separated by `border-r border-input`. The active step renders its number in `text-brand-orange`.

| Prop | Type |
|---|---|
| `steps` | `StepperStep[]` — each is `{ label: string }` |
| `current` | `number` (0-based) |
| `className` | `string` |

Step states: `done` (muted), `active` (`bg-card text-white`, orange step number), `upcoming` (reduced opacity).

```tsx
<Stepper
  steps={[
    { label: 'Account' },
    { label: 'Verify' },
    { label: 'Preferences' },
  ]}
  current={1}
/>
```

---

#### `OtpInput`

Six-cell (configurable) numeric OTP entry. Paste support fills all cells. Backspace on an empty cell moves focus to the previous cell. WebOTP (`autoComplete="one-time-code"`) is applied to the first cell only.

| Prop | Type | Notes |
|---|---|---|
| `value` | `string[]` | Controlled: array of single-digit strings |
| `onChange` | `(digits: string[]) => void` | Called on every keystroke |
| `onComplete` | `(code: string) => void` | Called when all cells are filled. Read the `code` argument — do not reconstruct from `value` state, which may not have committed yet |
| `disabled` | `boolean` | — |
| `length` | `number` | Default `6` |

```tsx
const [digits, setDigits] = useState(Array(6).fill(''))

<OtpInput
  value={digits}
  onChange={setDigits}
  onComplete={(code) => verifyOtp(code)}
  disabled={verifying}
/>
```

---

#### `Captcha`

Bot-protection widget backed by the Ciphera Captcha service. Supports proof-of-work (a tick, or no control at all with `start="auto"`), visual challenge, audio challenge, and puzzle challenge types — the server decides which to serve.

**It collects no behaviour signals (0.25.2).** Earlier versions recorded mouse movement, typing rhythm, scrolling, focus changes and touch pressure and posted a summary to `/behavior` on verify; nothing ever scored it, so the collection is gone from the widget and from the service. The widget makes two kinds of request: `/challenge` and `/verify`.

| Prop | Type | Default | Notes |
|---|---|---|---|
| `onVerify` | `(id: string, solution: string, token?: string) => void` | — | Required. `token` is the server-issued verification token |
| `className` | `string` | `''` | — |
| `apiUrl` | `string` | `'https://captcha.ciphera.net/api/v1'` | Override for staging or self-hosted instances |
| `logoUrl` | `string` | CDN mark URL | Logo shown in the verified state and branding widget |
| `brandColorClass` | `string` | `'text-brand-orange focus:ring-brand-orange'` | Tailwind classes for the checkbox accent |
| `borderColorClass` | `string` | `'border-brand-orange'` | Tailwind classes for the checkbox border |
| `action` | `string` | — | Sent to the verify endpoint for server-side action binding |
| `onError` | `(error: string) => void` | — | Called on network or verification errors. With `start="auto"`: only for an error the visitor can see (see below) |
| `disabled` | `boolean` | `false` | With `start="auto"` the check does not start while this is `true`, and starts when it turns `false` |
| `start` | `'click' \| 'auto'` | `'click'` | `'click'` waits for the "I am human" tick. `'auto'` runs a proof-of-work without one (0.25.8) |
| `onStatusChange` | `(status: CaptchaStatus) => void` | — | `'working' \| 'waiting' \| 'verified'`, on mount and on every change (0.25.8) |

The `apiUrl` should be sourced from a validated env schema (e.g. `@t3-oss/env-nextjs`). Do not rely on `process.env` interpolation at runtime in browser bundles.

```tsx
<Captcha
  apiUrl={env.NEXT_PUBLIC_CAPTCHA_API}
  onVerify={(_id, _sol, token) => setCaptchaToken(token ?? '')}
  onError={(msg) => setError(msg)}
/>
```

Callback props may be inline arrows, as above: the widget holds its challenge
and solved state across parent re-renders. A new `onVerify`/`onError` identity
never refetches the challenge — only mount, an explicit retry, a failed verify,
or an `apiUrl` change do.

**Start without a tick: `start="auto"` (0.25.8).** A proof-of-work needs nothing
from the visitor, so a page may run it unseen:

```tsx
<Captcha
  start="auto"
  action="signup"
  apiUrl={env.NEXT_PUBLIC_CAPTCHA_API}
  onVerify={(_id, _sol, token) => setCaptchaToken(token ?? '')}
  onStatusChange={setCaptchaStatus}
/>
```

- **While the check runs, and once it has passed, the widget draws nothing.** It
  renders one line for screen readers and takes no room in the layout. The 1.5 s
  pacing of the visible tick is skipped, so the token arrives as soon as the
  service has answered.
- **It shows itself in two cases only.** The service asks for a puzzle (or an
  image or audio challenge): the usual challenge appears, without a tick, under
  the label "Complete the challenge". Or the check has stopped and needs a
  retry: the label "Security check", one sentence, and "Retry".
- **An unattended proof-of-work is tried at most twice per mount.** A refused
  answer fetches a new challenge; without a bound, a service that keeps refusing
  would be asked for ever with nobody watching. After the second refusal the
  widget stops with "The security check did not finish." A challenge request
  that fails stops it at once, with that request's own error. "Retry" starts the
  count again.
- **`onError` is not called for a refusal the visitor never saw.** It is called
  when the widget stops (with the sentence it shows), and for a wrong answer to a
  puzzle, as with the tick.
- **`onStatusChange` tells the page whether to keep waiting.** `'working'`: there
  is nothing for the visitor to do, and a token may still arrive by itself (a
  disabled widget reports this too). `'waiting'`: the widget needs the visitor
  (the tick, a puzzle, or a retry), so a page that is waiting for the token
  should stop waiting and point at the widget. `'verified'`: a token has been
  reported through `onVerify`. With the default start the order of a normal check
  is `working`, `waiting`, `working`, `verified`; with `start="auto"` it is
  `working`, `verified`.
- **A token is good for 15 minutes and for one use.** To get a fresh one, mount
  the widget again (change its `key`). Each mount asks the service for a
  challenge, and a network that asks for many in a short time is sent puzzles.

**What it says when something goes wrong (reworded in 0.25.8).** Every line is a
sentence about the check, and none blames the visitor for a step they did not
take. The same string goes to `onError`. A rejected `fetch` carries the browser's
own wording ("Failed to fetch", "Load failed"); that is never shown.

| When | The widget says |
|---|---|
| A challenge request gets no answer | "The security check did not load. Check your connection." |
| The service answers a challenge request with an error | "The security check did not load." |
| The service limits the address (429) | "This network has sent too many requests. Please wait a moment." |
| The service refuses an answer | "The security check did not pass. Try again." |
| The answer cannot be sent | "The security check did not finish. Check your connection." |
| The solver fails, the reply cannot be read, or `start="auto"` has spent its tries | "The security check did not finish." |

Until 0.25.8 a refused answer read "Incorrect. Try again." (also for a
proof-of-work that had simply expired before the tick), an error the service
answered with read "Network error — could not reach the security service." while
a request with no answer read "Failed to load security check", and a failed send
showed the browser's message.

**Unmounting cancels in flight work, and your callbacks stop firing.** Both the
challenge request and the verify request carry an `AbortSignal` that is aborted
when the widget unmounts, and every continuation is gated on it. So a consumer
that navigates away mid-verification will **not** see a late `onVerify` or
`onError` for a form that no longer exists — the callbacks are gated, not just
the internal state. The same guard supersedes an older request with a newer one,
so a slow first response cannot overwrite a fresher challenge or clear a newer
request's `aria-busy`. Since 0.25.8 this also holds while the proof-of-work is
being solved: the worker takes no signal, so until then a widget that unmounted
during the solve still sent its answer and reported a token. `start="auto"`
solves at mount, where a remount for a fresh token would have hit exactly that.

⚠️ **Testing note.** Because the widget fetches on mount, a test that renders a
page containing `Captcha` without mocking `@ciphera-net/facet` makes a real
network call from the test environment. Under a runner that tears the DOM down
per file (vitest + jsdom), a slow response can settle after teardown. The abort
above is what stops that becoming a `ReferenceError: window is not defined`
attributed to no test in particular — but prefer mocking the package in page
tests that are not exercising the captcha itself.

**Verifying state.** While a check runs (with the tick, or on a puzzle), the widget draws its border as a progress
trace: 0→90% across the minimum 1.5 s verify window, creeping toward 96% if the
check takes longer, and closing to 100% in a short settle beat on success. The ring
inherits `brandColorClass` (stroke = `currentColor`). Under `prefers-reduced-motion`
the trace is replaced by a static dashed outline; the `Verifying...` label and
`aria-busy` remain the non-visual signals. There is no spinner.

---

#### `AuthErrorState`

Full-page auth failure surface. Every Ciphera frontend renders this one component so a
failed sign-in reads identically on Pulse and on ID.

Copy comes from the [auth vocabulary](#getautherrormessage--authmessagefromstatus--authmessagefromerrortype--autherrordetail):
pass a `type`, and the heading, explanation and icon follow. Apps do not hand it raw
developer strings.

| Prop | Type | Default | Notes |
|---|---|---|---|
| `type` | `AuthErrorType` | — | Required. Drives icon, heading, explanation and the retry affordance |
| `primaryAction` | `{ label, onClick }` | — | Required. The action that actually *fixes* the failure |
| `secondaryAction` | `{ label, onClick }` | — | Optional quieter escape hatch, rendered as a `link` button |
| `onRetry` | `() => void` | — | Retry the same operation. Rendered **only** when the type is `retryable` |
| `retryLabel` | `string` | `'Try again'` | — |
| `title` / `description` | `ReactNode` | vocabulary copy | Override only when the app knows strictly more |
| `busy` | `boolean` | `false` | Spins the primary button and disables every action |

```tsx
<AuthErrorState
  type="stale_attempt"
  primaryAction={{ label: 'Start sign-in again', onClick: restartOAuth }}
  secondaryAction={{ label: 'Back to the homepage', onClick: () => router.push('/') }}
/>
```

**The primary action must repair the failure, not navigate near it.** For a broken
sign-in that means clearing the stale local state and re-initiating the OAuth flow — a
plain link to a bare `/login` URL drops `client_id`, `redirect_uri`, `state` and the PKCE
challenge, so it lands the person on a page that cannot complete a sign-in.

`onRetry` is gated on the type's `retryable` flag rather than on the caller inspecting an
error message, so supplying a handler for a non-retryable type is safely ignored.

Accessibility: `role="alert"`, with the heading wired via `aria-labelledby` and the
explanation via `aria-describedby`.

---

#### `RecoveryPhraseDisplay`

Renders a recovery mnemonic in a numbered grid and has the user confirm they saved
it. Two confirmation modes: `retype` (the default) opens a second screen asking for
three random words before the "saved it" box and Continue; `acknowledge` keeps
everything on one screen and the ticked box is the whole confirmation. The word
count is derived from the phrase, so the same component handles a 12-word and a
24-word phrase without a prop.

| Prop | Type | Default | Notes |
|---|---|---|---|
| `phrase` | `string` | Required | Space-separated mnemonic. Word count is derived from it |
| `onConfirmed` | `() => void` | Required | Fired when the confirmation is complete (see `confirmation`) |
| `recoveryAvailable` | `boolean` | **Required, no default** | Whether the phrase can actually get an account back today |
| `confirmation` | `'retype' \| 'acknowledge'` | `'retype'` | `retype`: 3 challenge words + box on a second screen. `acknowledge`: box + Continue under the phrase, no second screen |
| `stageIndex` | `number` | — | Pass with `total` to render a `StepIndicator` |
| `total` | `number` | — | Pass with `stageIndex`; both or neither |

🔴 **`recoveryAvailable` is required on purpose and must never be given a default.**
It is service policy, not a design-system concern: the consuming app owns the single
constant that decides it and passes it in. A default here would let an app render
"this phrase is the only way back in" *by omission* — and the natural default a future
editor reaches for is `true`, which is the promise. When it is `false` the component
states what is true instead: recovery is paused, the password is currently the only way
in, the phrase does nothing yet, and it is still worth keeping.

The copy in this component is safety-critical and is pinned by a source-text test
(`RecoveryPhraseDisplay.honesty.test.ts`) that asserts the *claims*, not the prose.
Three surfaces once disagreed about what a recovery phrase could do while recovery was
switched off server-side; that test is why they cannot again. Read it before editing any
wording here.

Since **0.25.11** the word grid carries `translate="no"` and the `notranslate` class, so a
browser's page translation cannot rewrite the words and have a person write down the wrong
ones. A test asserts both. Any new place that shows phrase words must do the same.

Since **0.25.14** the two lines above the words read "Write these N words down. They're the only way back in." and, after a failed copy, "Copying didn't work. Select the words manually.", with no dashes.

Since **0.25.13** a **Download** button sits beside "Copy all words": two equal buttons,
8 px apart, in the copy button's style, in both confirmation modes. It saves
`ciphera-recovery-phrase.txt`, a plain text file made in the browser, so nothing is sent
anywhere. The file holds the title "Ciphera recovery phrase", one line on what the words do
and where to keep them, the numbered words, and the words again on one line that a person
can paste where Ciphera asks for the phrase (pasted, the numbered list would read every
number as a word). That line follows `recoveryAvailable` like the rest of the panel: while
recovery is paused, the file carries the panel's two paused statements instead, taken from
the same constants the panel draws. Tests pin the file's name and its exact content in both
states.

```tsx
// The app owns the flag; the component only renders what it is told.
import { recoveryAvailable } from '@/lib/auth/recovery-availability'

<RecoveryPhraseDisplay
  phrase={phrase}
  recoveryAvailable={recoveryAvailable}
  onConfirmed={() => setStage('done')}
  confirmation="acknowledge"
  stageIndex={2}
  total={4}
/>
```

Clipboard failure is surfaced ("Copying didn't work. Select the words manually.") rather than
swallowed; the words stay on screen as the manual fallback.

Accessibility: the heading takes focus on mount and on the display↔challenge swap, so a
stage transition lands the screen reader on the new heading. The copy-state message is
`aria-live="polite"`.

---


### Identity and shell

These components require an `AuthState` and a framework-agnostic `LinkComponent` prop so they work in any React router context.

```ts
// Types exported from @ciphera-net/facet
interface AuthState {
  user: { email: string | null; id?: string; [key: string]: any } | null
  loading: boolean
  logout: () => void
}
type LinkComponentType = ComponentType<{
  href: any
  children: ReactNode
  className?: string
  onClick?: MouseEventHandler<any>
  [key: string]: any
}>
```

---

#### `UserMenu`

Header or sidebar user menu. Shows display name / email, org switcher, navigation links, and sign-out. When `auth.loading` is `true`, renders a skeleton placeholder. When `auth.user` is `null`, renders "Sign in" / "Sign up" links.

🔴 **The identity slot has THREE states, not two.** Under zero-knowledge identity the address lives in a client-side vault, so an app can hold a perfectly valid session and still have no name and no email for it — a browser that has never unlocked, a private window, blocked site data. `Signed in as` is a **label**, and a label with nothing under it is a claim the component cannot support. It shipped that way until 0.18.0 (`user.email` was printed unguarded while `display_name` beside it was guarded) and drew the label over two empty rows on Pulse.

| the session is… | what renders |
|---|---|
| named | `Signed in as` + the name and/or the address |
| unnameable, and you passed `unidentifiedLabel` | your words, alone |
| unnameable, and you passed nothing | **nothing at all** |

⚠️ **The words belong to you, not to Facet.** Only your app knows *why* it cannot name somebody and what they can do about it, and a design system that invents copy about a product concept it does not own is copy that goes stale where nobody looks. Facet owns the structure and guarantees the honest default: pass nothing, get nothing.

⚠️ **Pass `unidentifiedLabel` only once you KNOW you cannot name them.** Passing it while a vault read is still in flight makes it flash before the real name arrives.

| Prop | Type | Default | Notes |
|---|---|---|---|
| `auth` | `AuthState` | — | Required |
| `LinkComponent` | `LinkComponentType` | — | Required |
| `orgs` | `any[]` | `[]` | Org list for `OrganizationSwitcher` |
| `activeOrgId` | `string \| null` | `null` | — |
| `onSwitchOrganization` | `(orgId: string \| null) => void` | — | Renders org switcher when provided |
| `onCreateOrganization` | `() => void` | — | — |
| `createOrgHref` | `string` | — | Link alternative to `onCreateOrganization` |
| `allowPersonalOrganization` | `boolean` | `true` | Shows "Personal" org context in switcher |
| `organizationLabels` | `{ heading?, create?, settings? }` | — | The words for the app's container: the switcher heading (default "Organizations"), its create action (default "Create Organization") and the settings entry (default "Organization Settings"). The words belong to the app; omit it and nothing changes. Pulse passes "Teams" / "Create team" / "Team settings" |
| `dashboardHref` | `string` | `'/'` | Dashboard link |
| `customItems` | `React.ReactNode` | — | Extra items after the Dashboard link; any click inside closes the menu. A row passed here, in `leadingItems` or in `endItems` carries its own `px-4 py-2` (see "Rows reach the menu's edges" below) |
| `leadingItems` | `React.ReactNode` | — | Items rendered first, in a section of their own above the switcher and the navigation group, with the menu's hairline after it; any click inside closes the menu. Pulse uses it for "Invite people" when someone works alone |
| `endItems` | `React.ReactNode` | — | Items last in the nav group, after Settings and above Sign Out. Not wrapped in close-on-click, so an inline control (e.g. a theme switch) can change a value with the menu open |
| `onOpenSettings` | `() => void` | — | When provided, calls this instead of navigating to `/settings` |
| `onOpenOrgSettings` | `() => void` | — | When provided, calls this instead of navigating to `/org-settings` |
| `compact` | `boolean` | `false` | Icon-only mode for sidebar placement |
| `anchor` | `'bottom' \| 'right'` | `'bottom'` | Dropdown position. `'right'` uses fixed positioning to escape `overflow:hidden` parents |
| `children` | `React.ReactNode` | — | Label content after the icon in compact mode |
| `unidentifiedLabel` | `React.ReactNode` | — | Shown **instead of** the identity block when the session has neither a name nor an address. Omit it and the block is not rendered at all. Never appears alongside a real name. |
| `avatar` | `React.ReactNode` | — | The person's avatar, in place of the generic person icon, in every trigger variant (a 28px slot). Pass `<Avatar seed={personAvatarSeed({ userId })} size={28} />` from **`@ciphera-net/facet-avatar`**. Facet core never renders avatars itself, so it carries no avatar renderer. Omit it and the icon renders as before. Since 0.25.0. |

The dropdown is rendered into `document.body` via `createPortal`.

**Rows reach the menu's edges (since 0.25.6).** The row under the pointer is painted across its whole box, so a
section of the menu holds no padding of its own and a row brings its own (`px-4 py-2`). Until 0.25.5 every
section was padded (`px-1 py-1`) and a row was `px-3 py-2`: the highlight floated 4 px inside the menu, with a
strip of the menu's ground on every side. A row passed in through `customItems`, `leadingItems` or `endItems`
takes `px-4 py-2` to line up with the menu's own. Each section carries `data-menu-list`; an empty one is not
drawn, and the hairline between two sections is the panel's alone.

```tsx
<UserMenu
  auth={auth}
  LinkComponent={Link}
  orgs={orgs}
  activeOrgId={activeOrgId}
  onSwitchOrganization={handleSwitchOrg}
  onOpenSettings={() => setSettingsOpen(true)}
  dashboardHref="/dashboard"
  anchor="bottom"
/>
```

With an avatar (since 0.25.0). The seed is the user ID, never an email:

```tsx
import { Avatar, personAvatarSeed } from '@ciphera-net/facet-avatar'

<UserMenu
  auth={auth}
  LinkComponent={Link}
  compact
  avatar={user ? <Avatar seed={personAvatarSeed({ userId: user.id })} size={28} /> : undefined}
/>
```

A zero-knowledge consumer, which can hold a session it cannot name:

```tsx
<UserMenu
  auth={auth}
  LinkComponent={Link}
  // Only once the app has LOOKED and knows the answer — never while resolving.
  unidentifiedLabel={vaultState === 'locked' ? 'Encrypted on this device' : undefined}
/>
```

---

#### `OrganizationSwitcher`

Organisation list rendered inside `UserMenu`. Can also be used standalone. Since 0.25.6 it draws no border,
padding or margin of its own and no space between two rows (a row is `px-4 py-2`): the menu it stands in draws
the hairline after it. Used on its own, give it its container's border.

| Prop | Type | Default |
|---|---|---|
| `orgs` | `any[]` | — |
| `activeOrgId` | `string \| null` | — |
| `onSwitch` | `(orgId: string \| null) => void` | — |
| `onCreate` | `() => void` | — |
| `createHref` | `string` | — |
| `allowPersonalOrganization` | `boolean` | `true` |
| `labels` | `{ heading?: string; create?: string }` | `{ heading: 'Organizations', create: 'Create Organization' }` |

The heading is set in the body face, not monospace: it is a section label, not code (it was `font-mono` until 0.23.0).

---

#### `AppLauncher`

Grid-based app switcher dropdown. Renders a `GridIcon` trigger button; the dropdown lists available Ciphera apps. Current app is highlighted with a muted background. Returns `null` when `apps` is empty.

| Prop | Type | Default | Notes |
|---|---|---|---|
| `apps` | `CipheraApp[]` | — | Required |
| `currentAppId` | `string` | — | Required; matched against `app.id` |
| `onAppClick` | `(app: CipheraApp) => void` | — | Intercepts navigation for SPA routing |
| `anchor` | `'bottom' \| 'right'` | `'bottom'` | — |
| `LinkComponent` | `ComponentType<AnchorHTMLAttributes<HTMLAnchorElement>>` | `<a>` | Injectable link renderer |

`CipheraApp` shape:

```ts
interface CipheraApp {
  id: string
  name: string
  description: string
  icon: string       // image URL
  href: string
  isAvailable: boolean
  isExternal?: boolean
}
```

```tsx
<AppLauncher
  apps={cipheraApps}
  currentAppId="pulse"
  LinkComponent={Link}
  anchor="bottom"
/>
```

---

#### `SessionExpiryWarning`

Full-screen expired-session modal. Pair with `useSessionRefresh` to drive the `show` prop.

| Prop | Type | Notes |
|---|---|---|
| `show` | `boolean` | Required |
| `onSignIn` | `() => void` | Optional — called when the user clicks "Sign in again" |

```tsx
const { showExpiredModal } = useSessionRefresh({
  isAuthenticated: !!user,
  onRefresh: refreshToken,
})

<SessionExpiryWarning show={showExpiredModal} onSignIn={logout} />
```

---

### Layout and app shell

Added in **0.11.0**. The chrome an authenticated application is built inside: a
collapsible rail, a breadcrumb bar, an inset content panel, and a ⌘K palette.

Every component here is **presentational**. None fetches data, none knows your
router, none reads a global store. They take props and render — which is what
lets two applications share one shell without sharing a single hook.

You will typically compose them once, in a single `AppShell` wrapper.

```tsx
'use client'
import Link from 'next/link'
import { usePathname } from 'next/navigation'
import {
  AppShell, NavRail, TopBar, SidebarToggle, Breadcrumb, PageHeader,
  CommandPalette, SidebarProvider, useSidebar,
} from '@ciphera-net/facet'

function Shell({ children }: { children: React.ReactNode }) {
  const pathname = usePathname()
  const { collapsed, toggle } = useSidebar()
  const [mobileOpen, setMobileOpen] = useState(false)
  const [paletteOpen, setPaletteOpen] = useState(false)

  const rail = (fluid = false) => (
    <NavRail
      groups={NAV_GROUPS}
      activePath={pathname}
      collapsed={collapsed}
      fluid={fluid}
      LinkComponent={Link}
      onOpenSearch={() => setPaletteOpen(true)}
      onItemClick={() => setMobileOpen(false)}
      // Function form: `fluid` forces expansion, so the logo must follow the
      // rail's effective state rather than the desktop `collapsed` prop.
      header={({ collapsed }) => <Logo collapsed={collapsed} />}
    />
  )

  return (
    <>
      <CommandPalette open={paletteOpen} onOpenChange={setPaletteOpen} groups={COMMANDS} />
      <AppShell
        sidebar={rail()}
        mobileSidebar={rail(true)}
        mobileOpen={mobileOpen}
        onMobileOpenChange={setMobileOpen}
        contentKey={pathname}
        topBar={
          <TopBar
            leading={<SidebarToggle collapsed={collapsed} onToggle={toggle} />}
            breadcrumb={<Breadcrumb items={crumbs} LinkComponent={Link} />}
            actions={<UserMenu auth={auth} LinkComponent={Link} compact />}
          />
        }
      >
        {children}
      </AppShell>
    </>
  )
}

// useSidebar() must run under the provider, so it wraps Shell rather than
// living inside it.
export default function Layout({ children }) {
  return (
    <SidebarProvider storageKey="myapp_sidebar_collapsed">
      <Shell>{children}</Shell>
    </SidebarProvider>
  )
}
```

#### `AppShell`

The frame. Renders the rail beside an inset content panel, and owns the mobile
drawer.

| Prop | Type | Notes |
| --- | --- | --- |
| `sidebar` | `ReactNode` | Desktop rail. Hidden below `md`. Omit for a frame with no navigation. |
| `mobileSidebar` | `ReactNode` | Drawer contents. Defaults to `sidebar` **cloned with `fluid` forced on**, so the fallback is a full-width drawer and never a 64px icon strip in a 288px panel. |
| `topBar` | `ReactNode` | Desktop chrome bar. See `TopBar`. |
| `mobileHeader` | `ReactNode` | Bar inside the content panel. **The shell hides it above `md`** — do not add your own `md:hidden`. |
| `mobileOpen` / `onMobileOpenChange` | `boolean` / `(open) => void` | Controlled drawer. |
| `mobileTitle` | `string` | Drawer heading. Default `"Navigation"`. |
| `contentKey` | `string` | Changing it replays the content enter transition. Pass the pathname, so navigating animates and a data refresh does not. |

Renders `<main id="main-content" tabIndex={-1}>`, so a skip link can target it.

The drawer is a real modal: `role="dialog"`, `aria-modal`, named by its heading,
focus moved to its close button on open and restored to the opener on close, and
dismissed with Escape.

Height is `100dvh`, never `100vh`: on mobile Safari and Chrome `vh` is the
*largest* viewport, with browser chrome retracted, so a `100vh` frame puts its
bottom edge permanently under the toolbar and the last row of every page is
unreachable. The drawer animates with framer-motion rather than
`tailwindcss-animate`, which is **not** part of the Facet preset and would
resolve to no styles at all in an app that has not installed it.

#### `NavRail`

The collapsible navigation rail.

| Prop | Type | Notes |
| --- | --- | --- |
| `groups` | `NavRailGroup[]` | `{ label?, items }`. Collapsed, a labelled group shows a rule instead of its name. |
| `activePath` | `string` | Current route. The rail derives active styling itself. |
| `collapsed` | `boolean` | Pair with `SidebarProvider` to persist. |
| `LinkComponent` | `LinkComponentType` | **Must forward refs when `collapsed`** — the tooltip trigger renders `asChild`. `next/link` does. |
| `header` / `footer` | `ReactNode \| (({ collapsed }) => ReactNode)` | Brand block; pinned bottom block. **Use the function form** when the slot's content changes with collapse — it receives the rail's *effective* state, which `fluid` forces to `false`. Passing the desktop rail's own `collapsed` to a drawer's header renders it half-collapsed. |
| `onOpenSearch` | `() => void` | Renders the search trigger. Omit it and no trigger appears. |
| `searchLabel` / `searchShortcut` | `string` | Default `"Search..."` / `"⌘ K"`. `searchShortcut` also drives `aria-keyshortcuts` (glyphs are translated: `⌘` → `Meta`), so the announced key always matches the shown one. Pass `""` to advertise none. |
| `pendingHref` | `string \| null` | Lights the destination before the route commits, so a slow page is not a dead click. |
| `onNavigate` / `onItemClick` | `(href) => void` / `() => void` | Route intent; and any click, for closing the drawer. |
| `fluid` | `boolean` | Full width, no collapse — for the mobile drawer. |
| `navProps` | `HTMLAttributes<HTMLElement>` | Applied to the scrolling `<nav>`; where tour anchors and test hooks go. |

`NavRailItem` is `{ label, href, icon?, leading?, match?, shortcut?, external?, key? }`.
`match: 'prefix'` keeps a section lit on its sub-pages; the default is exact.
`leading` replaces the icon slot with any node — a favicon, an avatar.

Labels fade to `opacity: 0` when collapsed rather than unmounting, so a row
never reflows mid-animation. Collapsed, each item gets a tooltip: the label is
invisible, so the tooltip is the only thing naming the destination.

#### `TopBar` and `SidebarToggle`

`TopBar` is three slots — `leading`, `breadcrumb`, `actions` — and is hidden
below `md`, where `AppShell`'s `mobileHeader` takes over.

`SidebarToggle` takes `{ collapsed, onToggle }` and labels itself with the
**action** it performs (`"Expand sidebar"` when collapsed), never the state.

🔴 **It renders ONE glyph — `SidebarSimple` — and carries state in the icon's
`weight` (`regular` collapsed, `fill` open). Do not change it back to swapping
between two icons.** Until 0.11.2 it swapped `CollapseRightIcon`/`CollapseLeftIcon`,
so the pictogram's *shape* changed on every toggle while Pulse held one icon and
varied only its fill — the two products disagreed on the most-clicked control in
the chrome. A test pins both the glyph identity and the two weights by comparing
against the real Phosphor component, so a revert fails by name.

#### `Breadcrumb`

`{ items, LinkComponent?, separator?, className? }`, where `BreadcrumbItem` is
`{ label, href?, icon?, key? }`.

The last item is always the current page: it renders `aria-current="page"` and
is never a link, even if it carries an `href`. `label` is a `ReactNode`, so a
crumb can itself be a control — this is how `EntityPicker` sits *inside* the
trail rather than beside it.

#### `PageHeader`

`{ title, description?, actions?, meta?, icon? }`. The title renders as the
page's single `h1` — the breadcrumb above it is navigation, this is the
document's name.

#### `EntityPicker`

A searchable dropdown for switching the active entity — the site, project or
workspace a page is scoped to.

| Prop | Type | Notes |
| --- | --- | --- |
| `items` | `EntityPickerItem[]` | `{ id, label, sublabel?, leading?, keywords? }`. `keywords` is matched but never rendered. |
| `activeId` / `onSelect` | `string \| null` / `(id) => void` | |
| `trigger` | `ReactNode` | Replaces the default label + caret. |
| `searchable` | `boolean` | Defaults to shown above 7 items. |
| `footer` | `ReactNode` | Pinned under the list — conventionally "create new". Clicking it closes the panel. |

The trigger is bare text, not a bordered control, because it is designed to
occupy one crumb of a `Breadcrumb`.

#### `CommandPalette`

The ⌘K palette, built on `cmdk`.

`{ open, onOpenChange, groups, placeholders?, emptyLabel?, title?, description? }`
where a group is `{ heading?, items }` and each item is a `CommandAction`:
`{ id, label, onSelect, leading?, shortcut?, keywords?, trailing? }`.

🔴 **`id` must be unique across every group, not just within one.** It is the
item's match value, and cmdk resolves the highlighted item by comparing those
values — two items sharing one would both read as selected, and Enter would
always fire the first. Namespace them (`page-settings`, `site-settings`).
Labels and `keywords` are scored separately, so matching still works on both.

**Fill the `leading` slot.** The palette renders it inside a
`shrink-0 opacity-60` wrapper, so pass the bare element (`leading={<Icon />}`,
not `leading={Icon}`) and do not restate the opacity.

🔴 **The panel styling goes on cmdk's `contentClassName`, not `className`.**
cmdk's `Command.Dialog` destructures `contentClassName` onto the Radix Content —
the element it tags `[cmdk-dialog]` — and **spreads the rest, `className`
included, onto the inner Command root**. Because `facet.css` animates
`[cmdk-dialog]`'s transform, and a transform makes an element the *containing
block* for its `position: fixed` descendants, putting the fixed panel one level
deeper made it resolve against that wrapper instead of the viewport: it flew in
from the document corner and snapped at the end. Fixed in **0.11.3**; two tests
assert the panel classes land on `[cmdk-dialog]` and that nothing inside it is
separately `fixed`.

**Motion lives in `facet.css`, not in class names.** The panel is centred and
fades/scales over 200ms via keyframes keyed off Radix's `data-state` (cmdk tags
`[cmdk-dialog]`/`[cmdk-overlay]`). 🔴 It is written as real CSS **because the
Facet preset ships no Tailwind plugins** — Pulse animates its palette with
`tailwindcss-animate` utilities (`animate-in`, `zoom-in-95`), and those class
names generate **no rules at all** in a consumer that lacks the plugin. Copying
Pulse's class list here would silently produce no animation. Same trap as the
drawer: see "Design principles".

🔴 **This component does not bind ⌘K.** It is fully controlled through
`open`/`onOpenChange`; the consuming app owns the keyboard shortcut. Bind it
document-wide and check for ⌘K *before* any "ignore while typing" guard — the
shortcut is expected to work while a field has focus.

Every entry carries its own `onSelect`. The palette navigates nothing and knows
no routes, so an application's permission gating stays in the application, where
it can actually be enforced — a palette that built its own route list would be
the one entry point that skipped those checks.

Matching characters in a label are tinted as you type, showing *why* a result
matched. Empty groups render nothing, headings included. Bind the shortcut
yourself; the palette does not install a global key listener.

#### `SidebarProvider` / `useSidebar`

Collapse state, persisted to `localStorage` and toggled with a key.

| Prop | Type | Notes |
| --- | --- | --- |
| `storageKey` | `string` | Default `"facet_sidebar_collapsed"`. Give each app its own. |
| `defaultCollapsed` | `boolean` | Default `true`. Used during SSR and before anything is stored. |
| `toggleKey` | `string \| null` | Default `"["`. `null` installs no shortcut. |
| `suspendShortcut` | `() => boolean` | Return `true` to make the shortcut a no-op while another interaction owns the rail — a product tour spotlighting it, whose overlay only re-measures on resize and would be stranded by a mid-run collapse. |

`useSidebar()` returns `{ collapsed, toggle, expand, collapse }`. `expand` and
`collapse` are idempotent; only `toggle` flips. The shortcut is ignored while
focus is in an input, textarea, select, or any `contentEditable` element.

---

### Settings

#### `ProfileSettings`

Full-page settings panel with a sidebar navigation (Profile / Security / Preferences tabs). Handles email update, display name update, password change, TOTP 2FA setup/disable, recovery code regeneration, passkey management, active session listing/revocation, and email notification preferences.

The component is **protocol-agnostic** — all crypto work is delegated to the `deriveAuthKey` callback. It never calls SRP or OPAQUE primitives directly.

**The password section states its cost (0.17.1 — 09-09-2026).** Its description
reads *"Update your password to keep your account secure. Changing it signs you
out of every device, including this one."* — because that is what happens: the
host revokes every session server-side on success, including the one reading the
form. It belongs in the section description rather than a toast, which arrives
after the decision, or a confirmation dialog, which asks a question the sentence
already answers. Approved in Pulse's settings-ceremonies round, 09-09-2026.

**Passkey rename (`onRenamePasskey`, added 0.13.0 — 03-09-2026).** Optional and independently
gated: omit it and each passkey row renders exactly as before. Supply it and the row grows a
**Rename** button that swaps the label for an inline `Input` seeded with the current name, with
Save / Cancel beside it.

It exists because **a name is the only thing that tells two passkeys apart** in this list — the id
is a base64url credential handle and the date is just a date. A user who enrols a second device
otherwise gets two identical rows and no safe way to pick which one to remove.

Behaviour worth knowing before you change it:

- The name is **trimmed**, and Save is `disabled` on a blank/whitespace draft. That `disabled` is
  the real gate: HTML implicit submission does nothing when the default button is disabled, so
  Enter cannot bypass it either (measured — with the button enabled the same keystroke does
  submit). The `if (!next)` line inside `onSubmit` is defence-in-depth for the day someone makes
  Save always-enabled, and is deliberately marked as unreachable rather than passed off as covered.
- On success the row is updated **locally**; `onListPasskeys` is not called again.
- On failure the editor **stays open with the typed name**, so nothing the user typed is lost.

Hosts wire it to `PATCH /api/v1/auth/webauthn/credentials/:id` with `{ display_name }`.

**Two-stage email change (`emailChange`, added 0.12.0 — 29-08-2026).** When the
optional `emailChange` prop is provided, the email form runs a verify-first
ceremony instead of the legacy immediate save (Iris Phase 0 #1, Direction A —
inline ledger):

```tsx
emailChange={{
  pending,                       // { newEmail } | null — host state, see below
  onRequest: async (newEmail, password) => { /* real re-auth + stage-1 request */ },
  onResend:  async () => { /* optional */ },
  onCancel:  () => { /* optional */ },
}}
```

- The form's button becomes **"Send confirmation link"**; the existing password
  overlay's confirm calls `onRequest(newEmail, password)` — the host runs a
  REAL re-auth (e.g. OPAQUE) and asks its backend to mail the link. Nothing
  about the account changes when it resolves.
- While `pending` is set, the form is replaced by an inline pending panel
  (amber dot, the new address, expiry + heads-up lines, Cancel/Resend), and the
  field keeps the **current** address — the truth until the link is opened.
- `pending` deliberately lives with the **host**, not the server: a
  zero-knowledge backend never holds a readable address, so the only party able
  to display "confirmation sent to X" is the client that just typed X. After a
  reload the plain form returns; the change still completes from the emailed
  link regardless.
- When `emailChange` is absent, the legacy `onUpdateProfile` path renders
  byte-for-byte unchanged — the prop is additive.

**Host owns the ceremony; no silent no-ops (updated 20-07-2026).** The sensitive
flows (email change, password change, delete account, disable 2FA, regenerate
recovery codes) do **not** require `user.email` to be populated. Hosts whose
session carries no in-session email (e.g. an OPAQUE app that runs a scoped
re-auth ceremony inside its own callback) are fully supported:

- **Password / email / delete.** The component still calls `deriveAuthKey` in a
  fixed order — for password change, current-password then new-password; for
  email change, current-email then new-email — so a host that intercepts
  `deriveAuthKey` can capture the **raw passwords by call order** and drive its
  own crypto inside `onUpdatePassword` / `onUpdateProfile` / `onDeleteAccount`.
  When `user.email` is present the derived keys are computed against it exactly
  as before (legacy hosts consuming the derived keys are unchanged); when it is
  absent, the derive still fires (so the capture seam works) and the raw
  password is passed through for delete.
- **Disable 2FA / regenerate codes.** These are pure second-factor operations —
  the backend ignores the password and validates a TOTP (or, for disable, a
  recovery) code. The component no longer short-circuits when `user.email` is
  empty; it always invokes `onDisable2FA(derived, secondFactor)` /
  `onRegenerateRecoveryCodes(derived, secondFactor)`, deriving the legacy key only
  when an email is present and otherwise passing the raw password through. The
  regenerate-codes modal now collects a **6-digit 2FA code** alongside the
  password and forwards it as `{ totp_code }` (the regenerate endpoint accepts a
  TOTP code only — no recovery-code fallback there).

Every path resolves to an explicit outcome: on success a toast/state update, on
failure the host callback throws and the component surfaces it via toast (and
inline error state for password/delete). No flow returns silently. The seam is
otherwise additive — `onRegenerateRecoveryCodes` gains a second `secondFactor`
argument (a fewer-arg host callback stays assignable, so id-frontend still
type-checks), and all other prop signatures are unchanged.

**Required props:**

| Prop | Type |
|---|---|
| `user` | `{ email: string; display_name?: string; totp_enabled: boolean; preferences?: { email_notifications?: … } }` |
| `onUpdateProfile` | `(email: string, currentDerivedKey: string, newDerivedKey: string) => Promise<void>` |
| `onUpdatePassword` | `(currentDerivedKey: string, newDerivedKey: string) => Promise<void>` |
| `onDeleteAccount` | `(derivedKey: string) => Promise<void>` |
| `onSetup2FA` | `() => Promise<{ secret: string; qr_code: string }>` |
| `onVerify2FA` | `(code: string) => Promise<{ recovery_codes?: string[] }>` |
| `onDisable2FA` | `(derivedKey: string, secondFactor: { totp_code?: string; recovery_code?: string }) => Promise<void>` |
| `onRegenerateRecoveryCodes` | `(derivedKey: string, secondFactor: { totp_code?: string; recovery_code?: string }) => Promise<{ recovery_codes: string[] }>` |
| `onGetSessions` | `() => Promise<{ sessions: Session[] }>` |
| `onRevokeSession` | `(sessionId: string) => Promise<void>` |
| `onUpdatePreferences` | `(prefs: any) => Promise<void>` |
| `deriveAuthKey` | `(password: string, email: string) => Promise<string>` |
| `refreshUser` | `() => Promise<void>` |
| `logout` | `() => void` |

**Optional props:**

| Prop | Type | Notes |
|---|---|---|
| `onUpdateDisplayName` | `(displayName: string) => Promise<void>` | Shows display-name field when provided |
| `onDeleteAllFiles` | `() => Promise<void>` | Called before account deletion when provided |
| `renderPreferences` | `React.ReactNode` | Extra content appended in the Preferences tab |
| `notificationOptions` | `{ key: string; label: string; description: string }[]` | Defaults to login/password/2FA alerts |
| `onRegisterPasskey` | `() => Promise<void>` | Shows Passkeys section when this + list + delete are provided |
| `onListPasskeys` | `() => Promise<{ credentials: { id: string; createdAt: string; display_name?: string \| null; prf_enabled?: boolean }[] }>` | — |
| `onDeletePasskey` | `(credentialId: string) => Promise<void>` | — |
| `onRenamePasskey` | `(credentialId: string, displayName: string) => Promise<void>` | Adds an inline Rename affordance to each passkey row (added 0.13.0) |
| `activeTab` | `'profile' \| 'security' \| 'preferences' \| 'danger-zone'` | Controlled tab — component uses its own state when omitted |
| `hideNav` | `boolean` | Hides the sidebar, renders only the content panel |
| `onTabChange` | `(tab: 'profile' \| 'security' \| 'preferences') => void` | Sync callback for externally controlled tabs |
| `hideNotifications` | `boolean` | Suppresses email-notification toggles (use when rendering them elsewhere) |
| `borderless` | `boolean` | Removes the outer card border (for use inside `SettingsModal`) |
| `hideDangerZone` | `boolean` | Hides the Danger Zone from the Profile tab |

`Session` type (for `onGetSessions`):

```ts
interface Session {
  id: string
  user_agent?: string         // deprecated; server now sends display_hint
  display_hint?: string       // e.g. "Firefox on macOS"
  ip_address?: string
  client_ip?: string
  ip_hash?: string
  created_at: string
  expires_at?: string
  is_current?: boolean
}
```

---

#### `SettingsModal`

Two-column modal (collapsible sidebar navigation + content area). Composable with any content — `ProfileSettings` can be placed as item content.

| Prop | Type | Default |
|---|---|---|
| `open` | `boolean` | — |
| `onClose` | `() => void` | — |
| `sections` | `SettingsSection[]` | — |
| `defaultSection` | `string` | — |
| `defaultItem` | `string` | — |
| `title` | `string` | `'Settings'` |

`SettingsSection`:

```ts
interface SettingsSection {
  id: string
  label: string
  description?: string
  icon?: React.ComponentType<{ className?: string }>
  items: SettingsItem[]
  defaultExpanded?: boolean
}
```

`SettingsItem`:

```ts
interface SettingsItem {
  id: string
  label: string
  content?: React.ReactNode   // rendered in the content pane when active
  href?: string               // renders as a link instead of a button
  external?: boolean          // opens in new tab when href is set
}
```

```tsx
<SettingsModal
  open={settingsOpen}
  onClose={() => setSettingsOpen(false)}
  defaultSection="account"
  sections={[
    {
      id: 'account',
      label: 'Account',
      icon: UserIcon,
      defaultExpanded: true,
      items: [
        {
          id: 'profile',
          label: 'Profile',
          content: (
            <ProfileSettings
              user={user}
              hideNav
              borderless
              /* …handlers */
            />
          ),
        },
      ],
    },
  ]}
/>
```

---

#### `NotificationToggleList`

Standalone email notification preferences block. Uses `Toggle` internally; highlights enabled rows with `bg-brand-orange/10 border-brand-orange`.

| Prop | Type |
|---|---|
| `title` | `string` |
| `description` | `string` |
| `icon` | `React.ReactNode` |
| `options` | `NotificationOption[]` — `{ key: string; label: string; description: string }` |
| `values` | `Record<string, boolean>` |
| `onToggle` | `(key: string) => void` |

```tsx
<NotificationToggleList
  title="Email Notifications"
  description="Choose which emails to receive."
  icon={<MailIcon className="w-5 h-5 text-brand-orange" />}
  options={notificationOptions}
  values={prefs}
  onToggle={(key) => handleToggle(key)}
/>
```

---

### Hooks

#### `useSessionRefresh`

Schedules proactive token refresh 2 minutes before expiry. Uses a module-level promise mutex so simultaneous refresh calls collapse into one, with a 30-second hard deadline so a hung refresh can never park that mutex and silently stop every later refresh in the tab. Handles tab visibility changes and cross-tab coordination via `localStorage`.

```ts
const { showExpiredModal, refreshWithMutex, refreshDetailed } = useSessionRefresh({
  isAuthenticated: boolean,
  sessionDurationMinutes?: number,   // default 15
  onRefresh: (signal?: AbortSignal) => Promise<SessionRefreshOutcome>,
  onExpired?: () => void,            // deprecated; use showExpiredModal instead
})
```

**`onRefresh` receives an `AbortSignal`** (0.10.0). Thread it into your fetch so the hook can actually **cancel** a refresh it has given up on when the 30-second deadline fires. It is optional — a caller that ignores it keeps the old race-without-cancel behaviour — but a refresh the client abandons while the server still completes it rotates the token server-side and strands the client on the old one (the lost-rotation shape). See `an internal note`.

```ts
onRefresh: (signal) => fetch('/api/auth/refresh', { method: 'POST', credentials: 'include', signal, body })
```

**`onRefresh` should say WHY it failed** (0.7.0). Returning a bare `boolean` still works and reads as definitive, but prefer the object form:

```ts
type SessionRefreshOutcome = boolean | { ok: boolean; transient?: boolean }
```

| Return | Meaning | What the hook does |
| --- | --- | --- |
| `{ ok: true }` / `true` | refreshed | clears the warning, resumes the schedule |
| `{ ok: false, transient: false }` / `false` | the **server rejected** the credential (401) | raises `showExpiredModal` immediately, and does **not** retry — asking again will not change a verdict |
| `{ ok: false, transient: true }` | no verdict reached — network error, 5xx, timeout | stays **silent** and retries on a backoff (5s → 15s → 45s → 2m → 5m) |

> 🔴 Collapsing those two failures into one boolean is what made "Session expired" appear on every network blip and every deploy that briefly 502'd: three attempts failed inside four seconds and the modal went up on a session the server had never rejected. A refresh you could not complete tells you nothing about whether the session is still valid — so do not tell the user it expired.
> See `an internal note` §4 F-G.

`showExpiredModal` — `boolean` that drives `<SessionExpiryWarning show={showExpiredModal} />`.

`refreshWithMutex` — the underlying debounced refresh function returning `Promise<boolean>`, exposed for manual calls (e.g. as an API client's 401 retry handler).

`refreshDetailed` — the same single-flight refresh returning the full `Promise<SessionRefreshResult>` (`{ ok, transient }`) instead of a boolean (0.10.0). 🔴 **Use this, not `refreshWithMutex`, in any handler that clears local session state on failure** — the boolean collapses `{ ok: false, transient: true }` (server unreachable, session may be fine) into the same `false` as a real 401, so wiping state on it logs the user out on every network blip.

```ts
export interface SessionRefreshResult { ok: boolean; transient: boolean }
```

---

#### `useSessionSync`

Cross-tab session synchronisation via `BroadcastChannel('ciphera_session')`. No-ops silently on browsers without `BroadcastChannel` support.

```ts
const { broadcast } = useSessionSync({
  onLogout?: () => void,
  onLogin?: (user: { id: string; email: string; display_name?: string }) => void,
  onRefresh?: () => void,
})

// Broadcast events to other tabs:
broadcast({ type: 'LOGOUT' })
broadcast({ type: 'LOGIN', user: { id, email } })
broadcast({ type: 'REFRESH' })
```

`SessionSyncMessage` union type is exported for TypeScript consumers.

---

### Utilities

#### `cn`

Combines `clsx` and `tailwind-merge`. Use for all conditional class merging inside and outside Facet components.

```ts
import { cn } from '@ciphera-net/facet'
cn('px-4 py-2', isActive && 'bg-brand-orange', className)
```

---

#### `getAuthErrorMessage` / `authMessageFromStatus` / `authMessageFromErrorType` / `authErrorDetail`

Map API errors to user-facing strings without leaking technical detail. This is the
estate's shared auth vocabulary — apps pick a type, they never author their own auth
copy or render a raw developer string.

```ts
import {
  getAuthErrorMessage,
  authMessageFromStatus,
  authErrorDetail,
  AUTH_ERROR_MESSAGES,
  AUTH_ERROR_DETAILS,
} from '@ciphera-net/facet'

// From a caught fetch error (checks .status, AbortError, TypeError/network)
const msg = getAuthErrorMessage(err)

// From an HTTP status code directly
const msg = authMessageFromStatus(401) // "Session expired, please sign in again."

// From an AuthErrorType
const msg = authMessageFromErrorType('network')

// Heading + explanation + retryability, for a full-page surface
const { title, description, retryable } = authErrorDetail('stale_attempt')
```

`AuthErrorType` is `'network' | 'expired' | 'invalid' | 'server' | 'stale_attempt'`.

`AUTH_ERROR_MESSAGES` holds the one-line canonical strings; `AUTH_ERROR_DETAILS` holds
the `{ title, description, retryable }` triple per type used by [`AuthErrorState`](#autherrorstate).

**`stale_attempt` vs `expired`.** `expired` means a *session* ended — the person was
signed in and no longer is. `stale_attempt` means a *sign-in attempt* can no longer be
completed: it sat too long, or a newer attempt in another tab replaced it. Nothing was
ever signed in, so "session expired" would misdescribe the account state. Use
`stale_attempt` for OAuth `state` that has no matching pending entry.

`retryable` says whether repeating the *same* operation can plausibly succeed. Consume
it instead of inspecting an error message to decide which controls to draw.

---

#### Motion constants

```ts
import {
  EASE_APPLE,
  DURATION_FAST, DURATION_BASE, DURATION_SLOW, DURATION_GENTLE,
  SPRING,
  TIMING,
} from '@ciphera-net/facet'
```

| Export | Value | Description |
|---|---|---|
| `EASE_APPLE` | `[0.32, 0.72, 0, 1]` | iOS-standard cubic-bezier — arrives rather than approaches |
| `DURATION_FAST` | `0.15` | Micro-interactions (hover, focus ring) |
| `DURATION_BASE` | `0.25` | Standard transitions |
| `DURATION_SLOW` | `0.4` | Heavier layout shifts |
| `DURATION_GENTLE` | `0.6` | Page-level entrances |
| `SPRING` | `{ type: 'spring', stiffness: 400, damping: 35 }` | Underdamped spring (~3 % overshoot) |
| `TIMING` | `{ duration: DURATION_BASE, ease: EASE_APPLE }` | Default tween object for framer-motion |

```tsx
import { motion } from 'framer-motion'
import { EASE_APPLE, DURATION_BASE, SPRING } from '@ciphera-net/facet'

<motion.div
  initial={{ opacity: 0, y: 8 }}
  animate={{ opacity: 1, y: 0 }}
  transition={{ duration: DURATION_BASE, ease: EASE_APPLE }}
/>
```

---

#### Icon aliases

All icons are aliased from `@phosphor-icons/react` using consistent `*Icon` suffixes so imports are stable even if the upstream icon name changes.

```ts
import { XIcon, LockIcon, UserIcon, MailIcon, SearchIcon } from '@ciphera-net/facet'
```

Full alias table:

| Alias | Phosphor source |
|---|---|
| `AlertTriangleIcon` | `Warning` |
| `ArrowDownRightIcon` | `ArrowDownRight` |
| `ArrowLeftIcon` | `ArrowLeft` |
| `ArrowRightIcon` | `ArrowRight` |
| `ArrowUpRightIcon` | `ArrowUpRight` |
| `BarChartIcon` | `ChartBar` |
| `BellIcon` | `Bell` |
| `BookOpenIcon` | `BookOpen` |
| `BoxIcon` | `Package` |
| `CheckCircleIcon` | `CheckCircle` |
| `CheckIcon` | `Check` |
| `ChevronDownIcon` | `CaretDown` |
| `ChevronLeftIcon` | `CaretLeft` |
| `ChevronRightIcon` | `CaretRight` |
| `ChevronUpDownIcon` | `CaretUpDown` |
| `CloudUploadIcon` | `CloudArrowUp` |
| `SidebarIcon` | `SidebarSimple` |
| `CollapseLeftIcon` | `CaretDoubleLeft` |
| `CollapseRightIcon` | `CaretDoubleRight` |

`SidebarIcon` is what `SidebarToggle` renders. `CollapseLeftIcon`/
`CollapseRightIcon` are no longer used by the shell as of 0.11.2 but remain
exported — they are published API, and removing them would be a breaking change
for no gain.
| `CopyIcon` | `Copy` |
| `CursorClickIcon` | `CursorClick` |
| `DeviceMobileIcon` | `DeviceMobile` |
| `DownloadIcon` | `DownloadSimple` |
| `EditIcon` | `PencilSimple` |
| `ExternalLinkIcon` | `ArrowSquareOut` |
| `EyeIcon` | `Eye` |
| `EyeOffIcon` | `EyeSlash` |
| `FunnelIcon` | `Funnel` |
| `GaugeIcon` | `Gauge` |
| `GithubIcon` | `GithubLogo` |
| `GlobeIcon` | `Globe` |
| `GridIcon` | `SquaresFour` |
| `GripVerticalIcon` | `DotsSixVertical` |
| `HeartIcon` | `Heart` |
| `HeartbeatIcon` | `Heartbeat` |
| `HomeIcon` | `House` |
| `LayoutDashboardIcon` | `Layout` |
| `LockIcon` | `Lock` |
| `LockClosedIcon` | `Lock` |
| `LogOutIcon` | `SignOut` |
| `MailIcon` | `Envelope` |
| `MenuIcon` | `List` |
| `MoonIcon` | `Moon` |
| `PathIcon` | `Path` |
| `PlusIcon` | `Plus` |
| `RefreshCwIcon` | `ArrowsClockwise` |
| `SearchIcon` | `MagnifyingGlass` |
| `SettingsIcon` | `Gear` |
| `Share2Icon` | `ShareNetwork` |
| `SunIcon` | `Sun` |
| `TrashIcon` | `Trash` |
| `TwitterIcon` | `XLogo` |
| `UserIcon` | `User` |
| `UsersIcon` | `Users` |
| `XIcon` | `X` |
| `ZapIcon` | `Lightning` |
| `SwissFlagIcon` | Custom SVG |

---

### Shared types

```ts
import type { AuthState, LinkProps, LinkComponentType, User } from '@ciphera-net/facet'
```

- **`User`** — `{ email: string | null; id?: string; [key: string]: any }`
- **`AuthState`** — `{ user: User | null; loading: boolean; logout: () => void }`
- **`LinkComponentType`** — `ComponentType<LinkProps>` — injectable link renderer

---

## License

Copyright (c) 2024-2026 Ciphera BV. Licensed under the GNU Affero General Public License v3.0 only. See [LICENSE](./LICENSE).
