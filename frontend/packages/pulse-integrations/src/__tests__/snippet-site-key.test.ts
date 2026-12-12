import { describe, it, expect } from 'vitest'
import { getIntegration, integrations, renderSnippet } from '../integrations'

/**
 * A site's key in the install snippets (0.1.4).
 *
 * The tracking script's tag may carry the site's key beside its domain
 * (`data-site-key`), so that a visit can be matched to its site when the domain the
 * tag names is not the one the site is registered under. `renderSnippet` writes
 * it in each snippet's own syntax, straight after the domain, on the core
 * script only.
 *
 * 🔑 These assert on RENDERED OUTPUT, like the companion's tests: the only
 * thing that matters is what a person pastes into their site.
 */

const WITH_CODE = integrations.filter((i) => i.snippet?.code).map((i) => i.id)
const TAGS = ['nextjs', 'astro', 'svelte', 'remix', 'gatsby'] as const
const KEY = '90a89df27dc1d0fd'
const DOMAIN = 'example.com'
const FLAG_SETS: readonly (readonly string[])[] = [
  [],
  ['data-no-scroll'],
  ['data-no-scroll', 'data-no-outbound', 'data-no-downloads'],
]
const COMPANION_SETS: readonly (readonly string[] | null)[] = [null, [], ['data-no-copy']]

const snippetOf = (id: string) => getIntegration(id)!.snippet!
const count = (haystack: string, needle: string) => haystack.split(needle).length - 1

/** Every combination of core flags and companion state, for one snippet. */
function eachShape(run: (flags: readonly string[], companion: readonly string[] | null, label: string) => void) {
  for (const flags of FLAG_SETS) {
    for (const companion of COMPANION_SETS) {
      run(flags, companion, `flags ${JSON.stringify(flags)}, companion ${JSON.stringify(companion)}`)
    }
  }
}

describe('the site key in a snippet', () => {
  /**
   * The syntax assertions below name the five tag snippets and nuxt. A seventh
   * snippet with code, or one in a syntax of its own, has to be placed in one
   * of the two groups (or given its own assertion) before this passes.
   */
  it('has a syntax assertion for every snippet that carries code', () => {
    expect([...WITH_CODE].sort()).toEqual([...TAGS, 'nuxt'].sort())
  })

  it('is written exactly once, whatever the flags and the companion', () => {
    for (const id of WITH_CODE) {
      eachShape((flags, companion, label) => {
        const out = renderSnippet(snippetOf(id), DOMAIN, flags, companion, KEY)
        expect(count(out, KEY), `${id}, ${label}: the key`).toBe(1)
        expect(count(out, 'data-site-key'), `${id}, ${label}: the attribute`).toBe(1)
      })
    }
  })

  it('is an attribute straight after the domain in the five tag snippets', () => {
    for (const id of TAGS) {
      const out = renderSnippet(snippetOf(id), DOMAIN, [], null, KEY)
      expect(out, id).toContain(
        `data-domain="${DOMAIN}" data-site-key="${KEY}" src="https://js.ciphera.net/script.js"`,
      )
    }
  })

  /**
   * 🔴 nuxt's script is an OBJECT LITERAL. The attribute form there would be a
   * syntax error in somebody's config file.
   */
  it("is a property straight after the domain in nuxt's object", () => {
    const out = renderSnippet(snippetOf('nuxt'), DOMAIN, [], null, KEY)
    expect(out).toContain(
      `'data-domain': '${DOMAIN}', 'data-site-key': '${KEY}', src: 'https://js.ciphera.net/script.js' }`,
    )
    expect(out).not.toContain('data-site-key="')
  })

  it('stands before the flags', () => {
    const next = renderSnippet(snippetOf('nextjs'), DOMAIN, ['data-no-scroll', 'data-no-outbound'], null, KEY)
    expect(next).toContain(
      `data-domain="${DOMAIN}" data-site-key="${KEY}" data-no-scroll data-no-outbound src="https://js.ciphera.net/script.js"`,
    )
    const nuxt = renderSnippet(snippetOf('nuxt'), DOMAIN, ['data-no-scroll'], null, KEY)
    expect(nuxt).toContain(
      `'data-domain': '${DOMAIN}', 'data-site-key': '${KEY}', 'data-no-scroll': '', src: 'https://js.ciphera.net/script.js' }`,
    )
  })

  /**
   * The companion reads nothing of its own: it carries no domain, and it must
   * carry no key. Read by LINE, on the line that loads the companion, because
   * the count above would also pass with the key on the companion alone.
   */
  it('is never written on the companion', () => {
    for (const id of WITH_CODE) {
      for (const companion of [[], ['data-no-copy']] as const) {
        const lines = renderSnippet(snippetOf(id), DOMAIN, ['data-no-scroll'], companion, KEY).split('\n')
        const companionLines = lines.filter((l) => l.includes('script.interactions.js'))
        expect(companionLines.length, `${id}: one companion line`).toBe(1)
        expect(companionLines[0], `${id}: the companion`).not.toContain('data-site-key')
        const keyed = lines.filter((l) => l.includes(KEY))
        expect(keyed.length, `${id}: one keyed line`).toBe(1)
        expect(keyed[0], `${id}: the keyed line is the core's`).toContain('data-domain')
      }
    }
  })

  /**
   * 🔴 A SNIPPET WITHOUT A KEY IS BYTE FOR BYTE WHAT IT WAS. A consumer that
   * has not loaded a site's key yet passes none, and must get the snippet every
   * earlier version rendered: never an empty attribute, never a stray space.
   */
  it('changes nothing when no key is passed', () => {
    for (const id of WITH_CODE) {
      eachShape((flags, companion, label) => {
        const before = renderSnippet(snippetOf(id), DOMAIN, flags, companion)
        for (const none of [undefined, null, ''] as const) {
          expect(
            renderSnippet(snippetOf(id), DOMAIN, flags, companion, none),
            `${id}, ${label}, key ${JSON.stringify(none)}`,
          ).toBe(before)
        }
      })
    }
  })

  it('adds the key and nothing else: without its one entry the snippet is the keyless one', () => {
    for (const id of WITH_CODE) {
      const entry = id === 'nuxt' ? ` 'data-site-key': '${KEY}',` : ` data-site-key="${KEY}"`
      eachShape((flags, companion, label) => {
        const keyed = renderSnippet(snippetOf(id), DOMAIN, flags, companion, KEY)
        expect(count(keyed, entry), `${id}, ${label}: the entry as written`).toBe(1)
        expect(keyed.replace(entry, ''), `${id}, ${label}`).toBe(
          renderSnippet(snippetOf(id), DOMAIN, flags, companion),
        )
      })
    }
  })

  /**
   * 🔴 THE SHAPE IS CHECKED, NOT TRUSTED. The key is written into code a person
   * pastes into their own site: a value with a quote in it could close the
   * attribute and open one of its own. Anything that is not exactly 16
   * characters of 0-9a-f is written nowhere.
   */
  it('writes nothing for a value that is not exactly a key', () => {
    const notKeys = [
      '90A89DF27DC1D0FD', // upper case
      '90a89df27dc1d0f', // 15 characters
      '90a89df27dc1d0fd0', // 17 characters
      '90a89df27dc1d0fg', // not hexadecimal
      ' 90a89df27dc1d0fd',
      '90a89df27dc1d0fd ',
      '90a89df27dc1d0fd\n', // a pattern's `$` matches before a final newline in many engines
      '90a89df2-7dc1-d0fd',
      '"><script>alert(1)</script>',
      'x" onload="alert(1)',
      "x', src: 'https://example.org/x.js', y: '",
    ]
    for (const bad of notKeys) {
      for (const id of WITH_CODE) {
        const out = renderSnippet(snippetOf(id), DOMAIN, ['data-no-scroll'], [], bad)
        expect(out, `${id}, ${JSON.stringify(bad)}`).toBe(
          renderSnippet(snippetOf(id), DOMAIN, ['data-no-scroll'], []),
        )
        expect(out, `${id}, ${JSON.stringify(bad)}`).not.toContain('data-site-key')
      }
    }
  })

  /**
   * The block styles (`attr`, `object`, and no style at all) put the
   * placeholder alone on a line and write one entry per line at its indent. No
   * shipped snippet uses them since 12-09-2026, but the renderer supports them
   * and a snippet added later may.
   */
  it('takes a line of its own at the placeholder indent in the block styles', () => {
    const tag = '<script\n  defer\n  data-domain="DOMAIN"\n  PULSE_FLAGS\n  src="https://js.ciphera.net/script.js"\n></script>'
    const keyedTag =
      `<script\n  defer\n  data-domain="x.test"\n  data-site-key="${KEY}"\n  data-no-scroll\n  src="https://js.ciphera.net/script.js"\n></script>`
    expect(renderSnippet({ code: tag, flagStyle: 'attr' }, 'x.test', ['data-no-scroll'], null, KEY)).toBe(keyedTag)
    expect(renderSnippet({ code: tag }, 'x.test', ['data-no-scroll'], null, KEY)).toBe(keyedTag)
    expect(renderSnippet({ code: tag, flagStyle: 'attr' }, 'x.test', [], null, KEY)).toBe(
      `<script\n  defer\n  data-domain="x.test"\n  data-site-key="${KEY}"\n  src="https://js.ciphera.net/script.js"\n></script>`,
    )

    const object = "script: [{\n    'data-domain': 'DOMAIN',\n    PULSE_FLAGS\n    src: 's',\n}]"
    expect(renderSnippet({ code: object, flagStyle: 'object' }, 'x.test', ['data-no-scroll'], null, KEY)).toBe(
      `script: [{\n    'data-domain': 'x.test',\n    'data-site-key': '${KEY}',\n    'data-no-scroll': '',\n    src: 's',\n}]`,
    )
    // Without a key and without flags the placeholder line still goes entirely.
    expect(renderSnippet({ code: object, flagStyle: 'object' }, 'x.test', [], null, null)).toBe(
      "script: [{\n    'data-domain': 'x.test',\n    src: 's',\n}]",
    )
  })

  it('leaves a snippet without a placeholder as it is, key or not', () => {
    expect(renderSnippet({ code: '<script src="s"></script>' }, 'x.test', [], null, KEY)).toBe(
      '<script src="s"></script>',
    )
  })
})
