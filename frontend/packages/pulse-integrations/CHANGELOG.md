# Changelog

Versions are released by tag (`v<version>`, see the README). Consumers pin the exact version
and bump it in their own PR.

## 0.1.4 - 2026-12-03

`renderSnippet` can write a site's key on the tracking script's tag. A consumer that passes no key
needs only the version bump: every snippet renders byte for byte as in 0.1.3.

- **`renderSnippet(snippet, domain, flags, interactionFlags?, siteKey?)`**: the new optional fifth
  argument is the site's key, 16 characters of `0-9a-f`. It is written as `data-site-key` on the core
  script, straight after the domain and before the flags, in the snippet's own syntax: an attribute
  in the five tag snippets (`data-domain="example.com" data-site-key="90a89df27dc1d0fd"`), a property in
  Nuxt's object (`'data-domain': 'example.com', 'data-site-key': '90a89df27dc1d0fd',`), and a line of its
  own at the placeholder's indent in the block styles.
- The key's shape is checked where it is written. `null`, an empty string, or a value that is not
  exactly a key writes nothing, so a value with a quote in it cannot reach the code a person pastes.
- The interaction companion never carries the key.
- No integration, tier or snippet text changed, and the registry snapshot fixture is untouched.

## 0.1.3 - 2026-11-14

One integration added and four removed. A consumer needs the version bump, and any test that names the
removed ids.

- **Cloudflare Zaraz** (`zaraz`, category `platform`): Pulse's own Custom Managed Component
  (https://github.com/ciphera-net/pulse-zaraz), deployed as a Worker in the site's own Cloudflare
  account and added in Zaraz under Tools Configuration → Third-party tools → Add new tool → Custom
  Managed Component. Tier `verified` (WebCM, the Managed Components runtime, renders the tracking
  script; pulse-zaraz's tests), install method `plugin`, no docs page yet (`docsSlug: null`), not in
  the install picker. Its setup note and button point at the repository. Its icon is
  Cloudflare's own logo (Simple Icons 16.37.0).
- **Removed: `notion`, `substack`, `linktree` and `amp`.** None of them can run the tracking script (no
  custom scripts on Notion, Substack or Linktree pages, no custom JavaScript on AMP pages), and the
  registry no longer lists a platform that cannot run Pulse. `snippet.unsupported`,
  `isInstallUnsupported` and the `amp-config` install method stay in the types, unused, so no consumer
  breaks; the unsupported test now pins that no entry is flagged.
- The registry now has 73 integrations.

## 0.1.2 - 2026-11-09

One integration added, nothing else changed: a consumer needs only the version bump.

- **Odoo** (`odoo`, category `platform`): Pulse's own module, installed from the Odoo Apps Store
  (https://apps.odoo.com/apps/modules/20.0/pulse_analytics, Odoo 20.0, with Odoo's Website app). Tier
  `verified` (a real Odoo 20.0 instance renders the tag, pulse-odoo's `scripts/verify.sh`),
  install method `plugin`, no docs page yet (`docsSlug: null`), not in the install picker. Its
  setup note and button point at the store. The registry now has 76 integrations.
- `copy-words.test.ts` lists "Website app" as Odoo's own term.

## 0.1.1 - 2026-11-07

Words only. No id, slug, key, URL, field name or export changed, so a consumer needs nothing
but the version bump.

- 19 user-visible strings used a retired word and now use the words of Pulse's settings (the
  settings copy deck): "the tracking script" instead of snippet, tag and embed, "site" instead
  of website and project. They are 4 descriptions, 13 setup notes and 2 tier descriptions. The
  Webflow note also names Webflow's own current menu (Site settings → Custom code → Head code)
  instead of the old "Project Settings".
- 6 more strings lost an em dash (3 descriptions, 2 notes, 1 tier description), and the two
  WordPress buttons read "Install plugin" (sentence case).
- A test (`copy-words.test.ts`) keeps the retired words, em dashes, filler words and
  title-case buttons out of every user-visible string. A third-party product's own term
  stays, each one listed with its reason.
- `node scripts/generate-snapshot.mjs --self` rebuilds `fixtures/registry-snapshot.json` from
  this package's own `src/`, because pulse-frontend's copy of the registry is gone.

## 0.1.0 - 2026-10-01

First release: the registry extracted from pulse-frontend's `lib/integrations.tsx`
(byte-identical, proved by the registry snapshot test).
