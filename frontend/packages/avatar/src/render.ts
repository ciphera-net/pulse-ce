import { Avatar as DiceBearAvatar, Style } from '@dicebear/core'
import openPeeps from '@dicebear/styles/open-peeps.json' with { type: 'json' }
import { AVATAR_OPTIONS } from './config'

/**
 * The synchronous renderer: a seed in, the avatar's SVG out. Pure and
 * server-safe — the `@ciphera-net/facet-avatar/render` entry, for anything that
 * is not a React tree (an email, a static page). `<Avatar>` loads this module
 * lazily, so a page pays for DiceBear and the style definition in a separate
 * chunk, never in its first-load JS.
 *
 * Rendered locally, always: no request leaves the page. DiceBear's hosted API
 * would receive every seed — every visitor key and user id — and is never used.
 */

/** The style's own licence, as its definition states it (asserted CC0 in tests). */
export const AVATAR_STYLE_LICENSE: string = openPeeps.meta.license.name

const style = new Style(openPeeps as ConstructorParameters<typeof Style>[0])

const MAX_CACHED = 1000
const cache = new Map<string, string>()

/** The avatar's SVG markup for one seed. Identical for the same seed, everywhere. */
export function avatarSvg(seed: string): string {
  return new DiceBearAvatar(style, { ...AVATAR_OPTIONS, seed }).toString()
}

/** The avatar as a `data:` URI, cached per seed (a roster renders many). */
export function avatarDataUri(seed: string): string {
  const hit = cache.get(seed)
  if (hit !== undefined) return hit
  const uri = new DiceBearAvatar(style, { ...AVATAR_OPTIONS, seed }).toDataUri()
  if (cache.size >= MAX_CACHED) cache.delete(cache.keys().next().value as string)
  cache.set(seed, uri)
  return uri
}
