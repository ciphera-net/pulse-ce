import { describe, expect, it } from 'vitest'
import * as pkg from '../index'

/**
 * The package replaces TWO dashboard modules, lib/integrations.tsx and
 * lib/docs.ts, so its runtime surface must be exactly their exports, and
 * nothing that merely happens to live in src/. Found missing 01-10-2026:
 * src/docs.ts existed but index.ts never re-exported it, which would have
 * failed the marketing app's build on its first guide page (PULSE-158).
 */
const EXPECTED = [
  // lib/docs.ts
  'DOCS_ORIGIN',
  'docsUrl',
  // lib/integrations.tsx
  'SNIPPET_FLAG_TOKEN',
  'SNIPPET_INTERACTIONS_TOKEN',
  'categoryLabels',
  'categoryOrder',
  'getGroupedIntegrations',
  'getIntegration',
  'getPickerIntegrations',
  'integrationDocsUrl',
  'integrations',
  'isInstallUnsupported',
  'renderSnippet',
  'supportTierDescriptions',
  'supportTierLabels',
].sort()

describe('public surface', () => {
  it('exports exactly what lib/integrations.tsx and lib/docs.ts exported', () => {
    expect(Object.keys(pkg).sort()).toEqual(EXPECTED)
  })

  it('docsUrl is the dashboard implementation (origin + trimmed path)', () => {
    expect(pkg.DOCS_ORIGIN).toBe('https://docs.ciphera.net/pulse')
    expect(pkg.docsUrl('/integrations/nextjs')).toBe('https://docs.ciphera.net/pulse/integrations/nextjs')
  })
})
