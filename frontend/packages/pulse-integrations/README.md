# @ciphera-net/pulse-integrations

The **integration registry** for Pulse — install snippets, support tiers, and category
metadata for every platform Pulse supports. Extracted from `pulse-frontend`'s
`lib/integrations.tsx` (01-10-2026, PULSE-158) so the dashboard and the marketing app
(`ciphera-net/pulse-website`) read **one** copy instead of two that could drift — the
`pulse-api-go` pattern applied to a frontend module instead of a wire contract.

**73 integrations across 7 categories.** SVG icons sourced from
[simple-icons](https://simpleicons.org), 24×24 viewBox.

---

## Table of Contents

1. [Install](#install)
2. [Usage](#usage)
3. [Exports](#exports)
4. [The site key in a snippet](#the-site-key-in-a-snippet)
5. [The D35 rule — code owns the support commitment](#the-d35-rule--code-owns-the-support-commitment)
6. [The words in the strings](#the-words-in-the-strings)
7. [Byte-identity with pulse-frontend](#byte-identity-with-pulse-frontend)
8. [Releasing](#releasing)
9. [Build](#build)

---

## Usage

```tsx
import {
  integrations,
  getIntegration,
  getGroupedIntegrations,
  getPickerIntegrations,
  isInstallUnsupported,
  renderSnippet,
  integrationDocsUrl,
  categoryLabels,
  supportTierLabels,
} from '@ciphera-net/pulse-integrations'

// A single integration by its route slug
const nextjs = getIntegration('nextjs')

// Grouped by category, in display order, empty categories dropped
const groups = getGroupedIntegrations()

// The install-flow framework picker (ranked entries first, then alphabetical)
const picker = getPickerIntegrations()

// Render an install snippet for a real domain, with the customer's chosen flags
if (nextjs?.snippet && !isInstallUnsupported(nextjs)) {
  const code = renderSnippet(nextjs.snippet, 'example.com', ['data-no-outbound'])
  // The same snippet with the site's key on the tag, straight after the domain
  const keyed = renderSnippet(nextjs.snippet, 'example.com', ['data-no-outbound'], null, '90a89df27dc1d0fd')
}
```

Both `ScriptSetupBlock`/`TierBadge` in the dashboard and the marketing guide pages
(`/integrations`, `/integrations/[slug]`, `/installation`) import from this package —
never from a local copy.

## Exports

**Types:** `IntegrationCategory` · `SupportTier` · `InstallMethod` · `FrameworkSnippet` ·
`InstallMeta` · `Integration`

**Constants:** `categoryLabels` · `categoryOrder` · `integrations` · `supportTierLabels` ·
`supportTierDescriptions` · `SNIPPET_FLAG_TOKEN` · `SNIPPET_INTERACTIONS_TOKEN` · `DOCS_ORIGIN`

**Functions:** `getIntegration(id)` · `isInstallUnsupported(integration)` ·
`getGroupedIntegrations()` · `getPickerIntegrations()` · `integrationDocsUrl(integration)` ·
`renderSnippet(snippet, domain, flags, interactionFlags?, siteKey?)` · `docsUrl(path?)`

Every name and signature is unchanged from `pulse-frontend`'s `lib/integrations.tsx` and
`lib/docs.ts` — a consumer switches only its import path. `src/__tests__/public-surface.test.ts`
pins the runtime export list to exactly those two modules'. The one addition since the
extraction is `renderSnippet`'s optional fifth argument (0.1.4, next section).

## The site key in a snippet

The tracking script's tag may carry its site's key beside the domain:

```html
<script defer data-domain="example.com" data-site-key="90a89df27dc1d0fd" src="https://js.ciphera.net/script.js"></script>
```

`renderSnippet`'s fifth argument writes it. The rules, each pinned by
`src/__tests__/snippet-site-key.test.ts`:

- **Where.** On the core script only, straight after the domain and before the flags. The
  interaction companion never carries it: that script reads nothing of its own.
- **In the snippet's own syntax.** An attribute in the five tag snippets
  (`data-site-key="90a89df27dc1d0fd"`), a property in Nuxt's object literal
  (`'data-site-key': '90a89df27dc1d0fd',`), and a line of its own at the placeholder's indent in
  the block styles.
- **The shape is checked here.** A key is exactly 16 characters of `0-9a-f`. `null`, an empty
  string, or anything else writes nothing. The key lands in code a person pastes into their
  own site, so a value with a quote in it must never reach the output.
- **Without a key nothing moves.** A call that passes no key renders byte for byte what the
  four-argument call renders, so a consumer that has not loaded a site's key yet shows the
  snippet as it always was.

## The D35 rule — code owns the support commitment

Per the owner ruling recorded in
`an internal note` §8 (D35): **install
snippets and support tiers stay in code, reviewed like code — only prose moves to the
CMS.** This package is where that commitment now lives:

- The `integrations` export is a build-breaking merge: every id in the registry **must**
  have a row in the internal `TIER_TABLE`, or the module throws at load — no integration
  ships without a declared, honest support tier.
- **`snippet.unsupported ⇒ no snippet, must carry a note`** is enforced the same way: a
  platform flagged `unsupported` that also carries `snippet.code` throws (a "you cannot
  install this" note printed above a copy-paste block is a contradiction), and one with
  no `snippet.note` throws too (the guide would have nothing to say). The flag is the
  *only* signal for "this platform forbids custom scripts at all" — never infer it from a
  missing `code`, a `special-handling` tier, or `custom-code-plan-gated`, all of which
  cover platforms that install fine (see `src/__tests__/integrations-unsupported.test.tsx`).
- `relatedIds` drives cross-linking between integration guides; it is data, reviewed in
  the same PR as everything else here, not CMS content.
- A new route or a new platform is therefore an engineering change to this package, with
  its own PR review — never a content edit on the CMS side.

## The words in the strings

What a person reads here (an integration's `name` and `description`, a snippet's `label`,
`note` and `cta.text`, and the category and support-tier labels and descriptions) uses the
words of Pulse's settings (`an internal note`, §1 and §2):
**the tracking script** (not snippet, tag or embed), **site** (not website or project),
**team**, **AI assistant**, **API key**. Sentence case, no em dashes, no filler.

Ids, keys and field names keep the old vocabulary on purpose, because consumers match on
them: `snippet`, `renderSnippet`, `InstallMethod` `'script-tag'`, `SupportTier`
`'standard-snippet'`. Change a word in a string, never in a key.

A third-party product's own term stays as that product spells it (Google Tag Manager's
"tag", Kirby's "snippets", the settings paths in Framer's and Webflow's own menus).
`src/__tests__/copy-words.test.ts` lists each one with its reason and fails on any other
retired word, em dash, filler word, a button that is not in sentence case, or an exception
that no longer matches a string.

## Byte-identity with pulse-frontend

`fixtures/registry-snapshot.json` is a snapshot of the **full exported data** — every
integration, every category label, every support-tier label/description, and
`renderSnippet`'s output (flags on and off, interactions null/empty/flagged) for every
integration that carries a snippet — extracted from `pulse-frontend`'s `origin/main` copy
of `lib/integrations.tsx` at the moment of extraction (commit
`371b80afc85141690f180bf89caa3e3c174439ef`), bundled with esbuild exactly the way
`pulse-frontend` bundles a one-off TS script (`scripts/run-ts.mjs`).

`src/__tests__/registry-snapshot.test.ts` rebuilds the identical shape from **this
package's own registry** and asserts deep equality against that fixture. It is mutation-sensitive by construction: a one-character change to a snippet, a category label, a
tier, or an icon path fails it. Regenerate the fixture (only when deliberately re-syncing
against a newer upstream extraction point — never to make a real divergence pass) with:

```bash
node scripts/generate-snapshot.mjs [path-to-pulse-frontend-checkout]
```

Since the extraction, `pulse-frontend`'s `lib/integrations.tsx` only re-exports this
package, so there is no upstream copy left to compare against and the registry is edited
here. After a deliberate change to a string, a tier or a snippet, rebuild the fixture from
this package's own `src/` and read its diff, which must show exactly the change you made:

```bash
node scripts/generate-snapshot.mjs --self
```

## Build

```bash
npm install
npm run build   # tsup -> dist/{index.js,index.cjs,index.d.ts}
npm run lint    # tsc --noEmit
npm test        # vitest run
```

## Package Exports

| Export | File |
|---|---|
| `.` | `dist/index.js` (ESM) / `dist/index.cjs` (CJS) / `dist/index.d.ts` (types) |
