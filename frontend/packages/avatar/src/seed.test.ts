import { describe, expect, it } from 'vitest'
import { personAvatarSeed, visitorAvatarSeed } from './seed'

describe('avatar seeds', () => {
  it('a person with no stored seed is seeded by their user id', () => {
    expect(personAvatarSeed({ userId: 'u-1' })).toBe('u-1')
    expect(personAvatarSeed({ userId: 'u-1', avatarSeed: null })).toBe('u-1')
    expect(personAvatarSeed({ userId: 'u-1', avatarSeed: '  ' })).toBe('u-1')
  })

  it('a generated (stored) seed wins over the user id', () => {
    expect(personAvatarSeed({ userId: 'u-1', avatarSeed: 'r1:abc' })).toBe('r1:abc')
  })

  it('a visitor is seeded by the visitor key, unchanged', () => {
    expect(visitorAvatarSeed('0123456789abcdef0123456789abcdef')).toBe('0123456789abcdef0123456789abcdef')
  })
})
