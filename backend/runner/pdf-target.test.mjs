import { test } from 'node:test'
import assert from 'node:assert/strict'
import { checkPdfTarget, parseAllowedOrigins, PDF_PRINT_OPTIONS, DEFAULT_PDF_ORIGINS } from './pdf-target.mjs'

const TOKEN = 'A'.repeat(20) + 'b_-9'.repeat(5) + 'xyz' // 43 base64url characters
const ORIGINS = DEFAULT_PDF_ORIGINS

test('a report print page on the allowed origin is accepted', () => {
  const r = checkPdfTarget(`https://pulse.ciphera.net/r/${TOKEN}/print?theme=light&pk=v1.1.abc`, ORIGINS)
  assert.equal(r.ok, true)
  const d = checkPdfTarget(`https://pulse.ciphera.net/r/${TOKEN}/print?theme=dark`, ORIGINS)
  assert.equal(d.ok, true)
})

test('anything that is not a report print page is refused before a browser starts', () => {
  const cases = [
    ['', 'url is required'],
    ['not a url', 'url is not parseable'],
    [`https://evil.example/r/${TOKEN}/print?theme=light`, 'url origin is not allowed for /pdf'],
    [`http://pulse.ciphera.net/r/${TOKEN}/print?theme=light`, 'url origin is not allowed for /pdf'],
    [`https://pulse.ciphera.net.evil.example/r/${TOKEN}/print?theme=light`, 'url origin is not allowed for /pdf'],
    [`https://user:pw@pulse.ciphera.net/r/${TOKEN}/print?theme=light`, 'url must not carry credentials'],
    ['https://pulse.ciphera.net/settings?theme=light', 'url is not a report print page'],
    [`https://pulse.ciphera.net/r/${TOKEN}?theme=light`, 'url is not a report print page'],
    [`https://pulse.ciphera.net/r/${TOKEN}x/print?theme=light`, 'url is not a report print page'],
    [`https://pulse.ciphera.net/r/../../admin/print?theme=light`, 'url is not a report print page'],
    [`https://pulse.ciphera.net/r/${TOKEN}/print`, 'theme must be light or dark'],
    [`https://pulse.ciphera.net/r/${TOKEN}/print?theme=blue`, 'theme must be light or dark'],
  ]
  for (const [raw, error] of cases) {
    const r = checkPdfTarget(raw, ORIGINS)
    assert.equal(r.ok, false, `accepted ${raw}`)
    assert.equal(r.error, error, raw)
  }
})

test('PDF_ALLOWED_ORIGINS replaces the default, and a bad entry allows nothing', () => {
  assert.deepEqual(parseAllowedOrigins({}), ['https://pulse.ciphera.net'])
  assert.deepEqual(parseAllowedOrigins({ PDF_ALLOWED_ORIGINS: ' https://pulse-staging.ciphera.net/ , nonsense ' }), ['https://pulse-staging.ciphera.net'])
  const staging = parseAllowedOrigins({ PDF_ALLOWED_ORIGINS: 'https://pulse-staging.ciphera.net' })
  assert.equal(checkPdfTarget(`https://pulse.ciphera.net/r/${TOKEN}/print?theme=light`, staging).ok, false)
  assert.equal(checkPdfTarget(`https://pulse-staging.ciphera.net/r/${TOKEN}/print?theme=light`, staging).ok, true)
})

test('the print is 16:9 with no margins and printed backgrounds', () => {
  assert.equal(PDF_PRINT_OPTIONS.printBackground, true)
  assert.equal(PDF_PRINT_OPTIONS.paperWidth, 13.333)
  assert.equal(PDF_PRINT_OPTIONS.paperHeight, 7.5)
  assert.ok(Math.abs(PDF_PRINT_OPTIONS.paperWidth / PDF_PRINT_OPTIONS.paperHeight - 16 / 9) < 0.001)
  for (const m of ['marginTop', 'marginBottom', 'marginLeft', 'marginRight']) assert.equal(PDF_PRINT_OPTIONS[m], 0)
  assert.equal(PDF_PRINT_OPTIONS.preferCSSPageSize, true)
  assert.throws(() => { PDF_PRINT_OPTIONS.paperWidth = 8.5 })
})
