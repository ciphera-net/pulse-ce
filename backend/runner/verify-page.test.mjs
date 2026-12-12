import { test } from 'node:test'
import assert from 'node:assert/strict'
import vm from 'node:vm'
import { isPulseScriptUrl, readSend, fulfilment, verifyRequest, VERIFY_INIT_SCRIPT, VERIFY_READ_PAGE } from './verify-page.mjs'

test('recognises the Pulse script, not its add-ons or look-alikes', () => {
  assert.equal(isPulseScriptUrl('https://js.ciphera.net/script.js'), true)
  assert.equal(isPulseScriptUrl('https://js.ciphera.net/script.js?v=2'), true)
  assert.equal(isPulseScriptUrl('https://js.ciphera.net/v1.7.0/script.js'), true)
  assert.equal(isPulseScriptUrl('https://js.ciphera.net/script.interactions.js'), false)
  assert.equal(isPulseScriptUrl('https://evil.example/js.ciphera.net/script.js'), false)
  assert.equal(isPulseScriptUrl('https://example.com/assets/script.js'), false)
  // A tag served from the site's own address counts once the page names it.
  assert.equal(isPulseScriptUrl('https://example.com/p/s.js', ['https://example.com/p/s.js']), true)
  assert.equal(isPulseScriptUrl(undefined), false)
})

test('reads a pageview, a custom event, an engagement beacon and a preflight', () => {
  assert.deepEqual(readSend('https://pulse-api.ciphera.net/api/v1/events', 'POST', '{"domain":"example.com","url":"https://example.com/"}'),
    { kind: 'event', method: 'POST', parsed: true, domain: 'example.com', siteKey: null, pageview: true })
  assert.equal(readSend('https://pulse-api.ciphera.net/api/v1/events', 'POST', '{"domain":"old.example","site":"aaaaaaaaaaaaaaaa"}').siteKey, 'aaaaaaaaaaaaaaaa')
  assert.equal(readSend('https://pulse-api.ciphera.net/api/v1/events', 'POST', '{"domain":"example.com","name":"signup"}').pageview, false)
  assert.equal(readSend('https://pulse-api.ciphera.net/api/v1/engagement', 'POST', '{"domain":"x"}').kind, 'engagement')
  assert.equal(readSend('https://pulse-api.ciphera.net/api/v1/engagement', 'POST', '{"domain":"x"}').pageview, false)
  assert.deepEqual(readSend('https://pulse-api.ciphera.net/api/v1/events', 'OPTIONS'), { kind: 'event', method: 'OPTIONS', preflight: true })
  assert.deepEqual(readSend('https://pulse-api.ciphera.net/api/v1/events', 'POST', 'not json'), { kind: 'event', method: 'POST', parsed: false })
})

test('answers the tracker without an id, with CORS for any origin', () => {
  const post = fulfilment('POST')
  assert.equal(post.responseCode, 202)
  assert.equal(Buffer.from(post.body, 'base64').toString(), '{}')
  assert.ok(post.responseHeaders.some((h) => h.name === 'Access-Control-Allow-Origin' && h.value === '*'))
  assert.equal(fulfilment('OPTIONS').responseCode, 204)
})

test('the injected scripts parse as browser JavaScript', () => {
  new vm.Script(VERIFY_INIT_SCRIPT)
  new vm.Script(VERIFY_READ_PAGE)
})

test('the page reader keeps the main tag and leaves the interactions add-on out', () => {
  const scripts = [
    { src: 'https://js.ciphera.net/script.js', attrs: { 'data-domain': 'example.com' } },
    { src: 'https://js.ciphera.net/script.interactions.js', attrs: {} },
    { src: 'https://example.com/app.js', attrs: {} },
  ].map((s) => ({ src: s.src, hasAttribute: (n) => n in s.attrs, getAttribute: (n) => s.attrs[n] ?? null }))
  const ctx = { document: { querySelectorAll: () => scripts }, location: { href: 'https://example.com/' }, window: {} }
  ctx.window = ctx
  const out = vm.runInNewContext(VERIFY_READ_PAGE, ctx)
  assert.deepEqual(JSON.parse(JSON.stringify(out.tags)), [{ src: 'https://js.ciphera.net/script.js', domain: 'example.com', siteKey: null }])
})

// A tag that names an old address still names its site by the key (R92, 10-12-2026): the reader keeps the key beside
// the address, and a tag that carries only a key is a tag too. MUTATION CHECK: drop siteKey from the map and the first
// tag loses its key; drop the data-site-key filter and the self-hosted tag is not read.
test('the page reader keeps the site key of each tag', () => {
  const scripts = [
    { src: 'https://js.ciphera.net/script.js', attrs: { 'data-domain': 'old.example', 'data-site-key': 'aaaaaaaaaaaaaaaa' } },
    { src: 'https://example.com/p/s.js', attrs: { 'data-site-key': 'bbbbbbbbbbbbbbbb' } },
  ].map((s) => ({ src: s.src, hasAttribute: (n) => n in s.attrs, getAttribute: (n) => s.attrs[n] ?? null }))
  const ctx = { document: { querySelectorAll: () => scripts }, location: { href: 'https://example.com/' }, window: {} }
  ctx.window = ctx
  const out = vm.runInNewContext(VERIFY_READ_PAGE, ctx)
  assert.deepEqual(JSON.parse(JSON.stringify(out.tags)), [
    { src: 'https://js.ciphera.net/script.js', domain: 'old.example', siteKey: 'aaaaaaaaaaaaaaaa' },
    { src: 'https://example.com/p/s.js', domain: null, siteKey: 'bbbbbbbbbbbbbbbb' },
  ])
})

test('a background check waits behind waiting jobs, and no check names its address in a log line', () => {
  const bg = verifyRequest({ url: 'https://example.com/', background: true })
  assert.equal(bg.background, true)
  assert.equal(bg.priority, false)
  assert.deepEqual(bg.logFields({ duration_ms: 5 }), { background: true, duration_ms: 5 })
  // A person's check keeps the priority lane; since 10-12-2026 its log lines name no address either.
  for (const body of [{ url: 'https://example.com/' }, { url: 'https://example.com/', background: 'true' }, { background: 1 }, null, 'x']) {
    const how = verifyRequest(body)
    assert.equal(how.background, false)
    assert.equal(how.priority, true)
    assert.deepEqual(how.logFields({ duration_ms: 5 }), { duration_ms: 5 })
    assert.equal(JSON.stringify(how.logFields({ http_status: 200 })).includes('example.com'), false)
  }
})

// A name that does not resolve is answered as evidence, in the shape pulse-backend's installcheck reads as an unreachable
// homepage (10-12-2026): the very fixture its own tests judge. MUTATION CHECK: change the page's error word or its status
// and this goes red, as does pulse-backend's TestAnUnresolvedNameIsAnUnreachableHomepage.
test('an unresolved name is the evidence of an unreachable homepage', async () => {
  const { unresolvedEvidence } = await import('./verify-page.mjs')
  const { readFileSync } = await import('node:fs')
  const fixture = JSON.parse(readFileSync(new URL('../internal/installcheck/testdata/unreachable.json', import.meta.url), 'utf8'))
  assert.deepEqual(unresolvedEvidence(), fixture)
  assert.notEqual(unresolvedEvidence(), unresolvedEvidence(), 'a fresh object each time')
})

// /verify's answer to a refused target: the evidence for a name that did not resolve, the refusal itself for the rest.
// MUTATION CHECK: answer every refusal 400 again and the dns case goes red; answer every one with evidence and the
// not_public case goes red (a private address must stay refused).
test('verify answers an unresolved name with evidence and keeps every other refusal', async () => {
  const { verifyRefusalAnswer, unresolvedEvidence } = await import('./verify-page.mjs')
  assert.deepEqual(verifyRefusalAnswer('dns', 'dns lookup failed for x.example: ENOTFOUND'), { status: 200, body: { evidence: unresolvedEvidence() } })
  for (const kind of ['not_public', 'invalid', 'other']) {
    assert.deepEqual(verifyRefusalAnswer(kind, 'refused'), { status: 400, body: { error: 'refused' } }, kind)
  }
})
