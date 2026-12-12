/**
 * What an avatar is seeded with. These two rules are the whole privacy story:
 *
 * - A PERSON is seeded by their stored avatar seed when they have generated one,
 *   else by their user id. Never by an email or a name: an avatar must not be a
 *   function of personal data, and Ciphera ID is zero-knowledge — the email is
 *   not even available in most places.
 * - A VISITOR is seeded by their visitor key, exactly as the pseudonym is. The
 *   key rotates every month, so the avatar rotates with the name: no lasting
 *   identity, and nothing new travels with the row.
 *
 * 🔑 `avatarSeed ?? userId` is fixed from the first release. Until a person
 * presses "Generate a new avatar" they have no stored seed, so the avatar they
 * have today is exactly the one they keep — adding the stored seed later
 * changes nobody's avatar on its own.
 */

/** The seed for a person's avatar. */
export function personAvatarSeed(person: { userId: string; avatarSeed?: string | null }): string {
  const stored = person.avatarSeed?.trim()
  return stored ? stored : person.userId
}

/** The seed for a visitor's avatar: the visitor key, unchanged. */
export function visitorAvatarSeed(visitorKey: string): string {
  return visitorKey
}
