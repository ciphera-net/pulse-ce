/**
 * The one avatar every Ciphera app draws (PUL-21, owner picks 12-10-2026):
 * DiceBear's Open Peeps, round, on a light background from Facet's calm palette.
 *
 * 🔴 Changing ANY value here changes EVERY person's and visitor's avatar, in
 * every app at once. The golden test (render.test.ts) fails on purpose when the
 * output moves; update its hashes only for a change that was decided.
 */

/**
 * Light grounds from the calm palette (slate, steel, sage, sand, mist, clay,
 * lightened), so the dark ink reads on Facet's dark UI and on light. No brand
 * orange: Facet reserves it for interactive states.
 */
export const AVATAR_BACKGROUNDS = ['d8c9a8', 'c9d1dc', 'a9bfae', 'd9b49f', 'b7c0d6'] as const

/**
 * Calm, friendly faces only. Open Peeps also draws rage, fear, contempt, a
 * monster and a cyclops, and at avatar size a few gentler ones still read
 * badly: `driven` and `serious` look cross, `solemn` sad, `smileLOL`'s tears
 * of laughter read as crying, and the heart-eyed `lovingGrin`s are too cute for
 * a data screen. These name real people's sessions (the visitor pseudonyms'
 * "calm, not cute" rule), so they are left out. Each was checked rendered.
 */
export const AVATAR_EXPRESSIONS = [
  'awe', 'blank', 'calm', 'cheeky', 'cute', 'explaining', 'eyesClosed',
  'smile', 'smileBig', 'smileTeethGap',
] as const

/** Glasses and sunglasses; never the eye patch. */
export const AVATAR_ACCESSORIES = [
  'glasses', 'glasses2', 'glasses3', 'glasses4', 'glasses5', 'sunglasses', 'sunglasses2',
] as const

/** The DiceBear options, apart from the seed. */
export const AVATAR_OPTIONS = {
  backgroundColor: [...AVATAR_BACKGROUNDS],
  expressionVariant: [...AVATAR_EXPRESSIONS],
  accessoriesVariant: [...AVATAR_ACCESSORIES],
  maskProbability: 0,
} as const
