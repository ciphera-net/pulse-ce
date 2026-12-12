/**
 * The words in the registry's user-visible strings.
 *
 * Pulse's settings retired a set of words (the settings copy deck, §2): the
 * dashboard and the marketing site read this registry, so the install panel and
 * the guides must not bring them back. Field names, ids and keys keep the old
 * vocabulary (`snippet`, `script-tag`, `standard-snippet`): a consumer matches
 * on them, and they are not what a person reads. This file covers only what a
 * person reads: names, descriptions, setup notes, labels, button text, tier and
 * category labels.
 *
 * A third-party product's own words stay as that product spells them (Google
 * Tag Manager's "tag", Kirby's "snippets", Framer's "Site Settings"). Each one
 * is an entry in THIRD_PARTY below with a reason, and a test fails when an
 * entry no longer matches anything, so an exception cannot outlive its string.
 */
import { describe, it, expect } from 'vitest'
import {
  integrations,
  categoryLabels,
  supportTierLabels,
  supportTierDescriptions,
} from '../integrations'

interface Visible {
  /** Where the string lives, for a failure message. */
  where: string
  /** The integration the string belongs to, or `registry` for the shared labels. */
  owner: string
  text: string
}

function visibleStrings(): Visible[] {
  const out: Visible[] = []
  for (const i of integrations) {
    out.push({ where: `${i.id}.name`, owner: i.id, text: i.name })
    out.push({ where: `${i.id}.description`, owner: i.id, text: i.description })
    if (i.snippet?.label) out.push({ where: `${i.id}.snippet.label`, owner: i.id, text: i.snippet.label })
    if (i.snippet?.note) out.push({ where: `${i.id}.snippet.note`, owner: i.id, text: i.snippet.note })
    if (i.snippet?.cta) out.push({ where: `${i.id}.snippet.cta.text`, owner: i.id, text: i.snippet.cta.text })
  }
  for (const [k, v] of Object.entries(categoryLabels)) out.push({ where: `categoryLabels.${k}`, owner: 'registry', text: v })
  for (const [k, v] of Object.entries(supportTierLabels)) out.push({ where: `supportTierLabels.${k}`, owner: 'registry', text: v })
  for (const [k, v] of Object.entries(supportTierDescriptions)) {
    out.push({ where: `supportTierDescriptions.${k}`, owner: 'registry', text: v })
  }
  return out
}

/** A third-party product's own term, by integration id: removed from the
 *  string before the retired-word check, because Pulse cannot rename it. */
const THIRD_PARTY: Record<string, { phrase: string; reason: string }[]> = {
  gtm: [
    { phrase: 'Google Tag Manager', reason: "the product's name" },
    { phrase: 'Custom HTML tag', reason: "Google Tag Manager's name for the item a person creates there" },
  ],
  kirby: [{ phrase: 'PHP snippets', reason: "Kirby's own name for a reusable template file" }],
  framer: [{ phrase: 'Site Settings → Custom Code', reason: "Framer's own settings path" }],
  webflow: [{ phrase: 'Site settings → Custom code → Head code', reason: "Webflow's own settings path" }],
  odoo: [{ phrase: 'Website app', reason: "Odoo's name for its site builder app, which the module needs" }],
}

// The words settings stopped saying (copy deck §2), as whole words.
const RETIRED = /\b(snippets?|tags?|embed(?:s|ded)?|workspaces?|organi[sz]ations?|websites?|projects?|mcp|tokens?|secrets?)\b/i

// Settings pages that no longer exist under those names (copy deck, the ten
// pages that replaced them), and the labels that went with them.
const OLD_PULSE_PATHS = /\b(Site Settings|Settings\s*(?:→|>)\s*(?:Site|Integrations)|Visibility|Bot & Spam|API Keys tab|MCP tab)\b/i

function withoutThirdParty(v: Visible): string {
  let text = v.text
  for (const { phrase } of THIRD_PARTY[v.owner] ?? []) text = text.split(phrase).join('')
  return text
}

describe('user-visible strings use the settings words', () => {
  const all = visibleStrings()

  it('reads the whole registry (sanity: the walk is not empty)', () => {
    expect(all.length).toBeGreaterThan(200)
  })

  it('uses none of the retired words outside a third-party term', () => {
    const hits = all
      .map((v) => ({ where: v.where, match: RETIRED.exec(withoutThirdParty(v))?.[0], text: v.text }))
      .filter((h) => h.match)
    expect(hits, 'say "the tracking script", "site" or "AI assistant" (copy deck §2)').toEqual([])
  })

  it('names no settings page that was renamed or removed', () => {
    const hits = all
      .map((v) => ({ where: v.where, match: OLD_PULSE_PATHS.exec(withoutThirdParty(v))?.[0], text: v.text }))
      .filter((h) => h.match)
    expect(hits, 'point at Settings → General / Goals / Sharing / Privacy / Data / Team / Billing / Developers').toEqual([])
  })

  it('keeps every third-party exception pointing at a string that still carries it', () => {
    for (const [owner, entries] of Object.entries(THIRD_PARTY)) {
      for (const { phrase, reason } of entries) {
        const found = all.some((v) => v.owner === owner && v.text.includes(phrase))
        expect(found, `${owner}: "${phrase}" (${reason}) no longer appears in any string; remove the exception`).toBe(true)
      }
    }
  })
})

describe('user-visible strings follow the voice rules', () => {
  const all = visibleStrings()

  it('has no em dash (copy deck §1.10)', () => {
    expect(all.filter((v) => v.text.includes('—')).map((v) => v.where)).toEqual([])
  })

  it('has no filler word and no exclamation mark (copy deck §1.10)', () => {
    const hits = all.filter((v) => /\b(please|simply|just|easily)\b|!/i.test(v.text)).map((v) => v.where)
    expect(hits).toEqual([])
  })

  it('writes every button in sentence case (copy deck §1.6)', () => {
    const buttons = integrations.flatMap((i) => (i.snippet?.cta ? [{ id: i.id, text: i.snippet.cta.text }] : []))
    expect(buttons.length).toBeGreaterThan(0)
    for (const b of buttons) {
      const [, ...rest] = b.text.split(' ')
      expect(rest.filter((w) => /^[A-Z]/.test(w)), `${b.id}: "${b.text}"`).toEqual([])
    }
  })
})
