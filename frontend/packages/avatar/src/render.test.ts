import { createHash } from 'node:crypto'
import { describe, expect, it } from 'vitest'
import { AVATAR_STYLE_LICENSE, avatarDataUri, avatarSvg } from './render'
import { AVATAR_ACCESSORIES, AVATAR_EXPRESSIONS, AVATAR_OPTIONS } from './config'

const sha = (s: string) => createHash('sha256').update(s).digest('hex').slice(0, 16)
// A user id, a visitor key, and a stored seed — the three shapes a seed takes.
// Made-up values in each shape — never a real id or key.
const SEEDS = ['00000000-0000-4000-8000-000000000001', '0123456789abcdef0123456789abcdef', 'r1:7f3c9a', 'x']

describe('facet-avatar renderer', () => {
  it('is CC0 artwork — no attribution owed anywhere it is shown', () => {
    expect(AVATAR_STYLE_LICENSE).toMatch(/^CC0/)
  })

  it('is deterministic: the same seed gives the same SVG, different seeds differ', () => {
    expect(avatarSvg(SEEDS[0])).toBe(avatarSvg(SEEDS[0]))
    expect(new Set(SEEDS.map(avatarSvg)).size).toBe(SEEDS.length)
  })

  it('serves the cached data URI for a repeated seed', () => {
    const a = avatarDataUri(SEEDS[1])
    expect(a.startsWith('data:image/svg+xml')).toBe(true)
    expect(avatarDataUri(SEEDS[1])).toBe(a)
  })

  // 🔴 GOLDEN. These hashes ARE everybody's avatars. A DiceBear upgrade, a
  // palette or option change, or anything else that moves them fails here, on
  // purpose: changing every person's avatar must be a decision, not a side effect.
  it('draws exactly the avatars it drew at release', () => {
    expect(Object.fromEntries(SEEDS.map((s) => [s, sha(avatarSvg(s))]))).toMatchInlineSnapshot(`
      {
        "00000000-0000-4000-8000-000000000001": "8b91476a33a6c393",
        "0123456789abcdef0123456789abcdef": "7cc4a29921fbcb15",
        "r1:7f3c9a": "c2cdc35ade185181",
        "x": "0afde015aacd7a4e",
      }
    `)
  })

  it('keeps faces calm and never draws a mask or an eye patch', () => {
    expect(AVATAR_EXPRESSIONS).not.toContain('rage')
    expect(AVATAR_EXPRESSIONS).not.toContain('veryAngry')
    expect(AVATAR_EXPRESSIONS).not.toContain('fear')
    expect(AVATAR_EXPRESSIONS).not.toContain('contempt')
    expect(AVATAR_EXPRESSIONS).not.toContain('monster')
    for (const stern of ['driven', 'serious', 'solemn', 'smileLOL', 'lovingGrin1', 'lovingGrin2']) {
      expect(AVATAR_EXPRESSIONS).not.toContain(stern)
    }
    expect(AVATAR_ACCESSORIES).not.toContain('eyepatch')
    expect(AVATAR_OPTIONS.maskProbability).toBe(0)
  })
})
