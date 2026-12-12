// Export the audit-description catalogue for the Pulse frontend.
//
// WHY THIS EXISTS. Every stored check used to carry the full ~89-audit
// catalogue INCLUDING Lighthouse's static description prose — roughly 33 KB of
// identical English per row, re-stored daily, per site, per strategy. The prose
// is a pure function of the Lighthouse version, so it belongs in the bundle
// once rather than in the database N times. The checker now strips
// `description` before writing (decision D3) and the page resolves it from this
// file by audit id.
//
// WHY IT IS GENERATED, NOT HAND-WRITTEN. It has to match the Lighthouse version
// that actually ran, and it must be regenerable in one command when that
// version is bumped. The source is each audit class's own `meta.description`,
// read from the pinned package — no network, no live page, no run-to-run
// variation. `formattedDefault` is the en-US resolution of the ICU message,
// which is exactly the string PSI used to return.
//
// The markdown link syntax `[text](url)` is preserved verbatim: the page's
// AuditDescription component parses it and rewrites the URLs through
// lib/learn-links.ts, so stripping or pre-resolving links here would silently
// drop that remapping.
//
// USAGE
//   node scripts/export-audit-descriptions.mjs --out <path>
//
// Regenerate into the frontend with:
//   node scripts/export-audit-descriptions.mjs \
//     --out ../../pulse-frontend/lib/pagespeed/audit-descriptions.json
//
// ⚠️ An audit id present in a stored check but absent from this file renders
// title-only. That is the correct degradation for an id from an older
// Lighthouse — it is NOT a reason to fall back to a description from a
// different version, which would attribute the wrong guidance to the run.

import { writeFileSync, readFileSync, mkdirSync } from 'node:fs'
import { dirname } from 'node:path'

const args = process.argv.slice(2)
const outIdx = args.indexOf('--out')
const outPath = outIdx >= 0 ? args[outIdx + 1] : './audit-descriptions.json'
if (!outPath) {
  console.error('usage: export-audit-descriptions.mjs --out <path>')
  process.exit(1)
}

const lighthouseVersion = JSON.parse(
  readFileSync(new URL('../node_modules/lighthouse/package.json', import.meta.url), 'utf8'),
).version

const { default: defaultConfig } = await import('lighthouse/core/config/default-config.js')

// Config entries are either a bare path string or { path }. Anything else is a
// shape this script has not seen and must fail loudly rather than skip — a
// silently-skipped audit becomes a title-only row in production with no signal.
const auditPaths = defaultConfig.audits.map(entry => {
  if (typeof entry === 'string') return entry
  if (entry && typeof entry.path === 'string') return entry.path
  throw new Error(`unrecognised audit config entry: ${JSON.stringify(entry)}`)
})

const descriptions = {}
const skipped = []

for (const path of auditPaths) {
  const mod = await import(`lighthouse/core/audits/${path}.js`)
  const audit = mod.default
  const meta = audit?.meta
  if (!meta?.id) {
    skipped.push({ path, reason: 'no meta.id' })
    continue
  }
  const d = meta.description
  // An IcuMessage carries formattedDefault; a plain string is already resolved.
  const text = typeof d === 'string' ? d : d?.formattedDefault
  if (!text) {
    skipped.push({ path, reason: 'no description' })
    continue
  }
  descriptions[meta.id] = text
}

const payload = {
  // Underscore-prefixed so it cannot collide with a Lighthouse audit id, which
  // are all kebab-case.
  _lighthouse_version: lighthouseVersion,
  _generated_by: 'runner/scripts/export-audit-descriptions.mjs',
  descriptions,
}

mkdirSync(dirname(outPath), { recursive: true })
writeFileSync(outPath, JSON.stringify(payload, null, 2) + '\n')

console.log(
  `wrote ${Object.keys(descriptions).length} descriptions for lighthouse ${lighthouseVersion} -> ${outPath}`,
)
if (skipped.length) {
  console.log(`skipped ${skipped.length}:`)
  for (const s of skipped) console.log(`  ${s.path} (${s.reason})`)
}
