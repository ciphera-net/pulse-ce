import { describe, it, expect } from 'vitest'
import { docsUrl, DOCS_ORIGIN } from '../docs'

// The source-text guard that walked app/components/lib for a hand-typed
// help.ciphera.net/docs URL lives in pulse-frontend (lib/__tests__/docs.test.ts)
// — it scans that repo's own app/ and components/ trees, which don't exist in
// this package. Only the docsUrl/DOCS_ORIGIN unit tests move here, since
// docsUrl is vendored into this package as integrations.tsx's one dependency.

describe('docsUrl', () => {
  it('returns the docs home with no path', () => {
    expect(docsUrl()).toBe('https://docs.ciphera.net/pulse')
  })

  it('builds a full URL under the docs origin', () => {
    expect(docsUrl('billing#pageview-limits')).toBe(
      'https://docs.ciphera.net/pulse/billing#pageview-limits',
    )
  })

  it('tolerates a leading slash', () => {
    expect(docsUrl('/csp')).toBe('https://docs.ciphera.net/pulse/csp')
  })

  it('DOCS_ORIGIN carries no trailing slash', () => {
    expect(DOCS_ORIGIN.endsWith('/')).toBe(false)
  })
})
