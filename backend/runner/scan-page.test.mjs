import { test } from 'node:test'
import assert from 'node:assert/strict'
import vm from 'node:vm'
import { readFileSync } from 'node:fs'
import {
  servedPaths, TOKEN_ENV, SCAN_CHROME_FLAGS, scanUserAgent, SCANNER_TOKEN, checkScanTarget, shouldFail,
  addRequest, cookieEvidence, newEvidence, finishEvidence, SCAN_LIMITS, SCAN_READ_PAGE, SCAN_GLOBALS, checkGlobals,
  scanReadPage, MAX_GLOBALS,
} from './scan-page.mjs'

test('each mode serves its own paths and nothing else', () => {
  assert.deepEqual(servedPaths('lighthouse'), ['/run', '/capture', '/pdf', '/verify'])
  assert.deepEqual(servedPaths('scan'), ['/scan'])
  assert.deepEqual(servedPaths('picture'), ['/picture'])
  assert.equal(servedPaths('lighthouse').includes('/scan'), false)
  assert.equal(servedPaths('both'), null)
  assert.equal(servedPaths('constructor'), null)
  assert.notEqual(TOKEN_ENV.scan, TOKEN_ENV.lighthouse)
  assert.notEqual(TOKEN_ENV.picture, TOKEN_ENV.scan)
  assert.notEqual(TOKEN_ENV.picture, TOKEN_ENV.lighthouse)
})

test('scan mode hardens Chrome and never opens its DevTools socket to pages (review C2, C5)', () => {
  // ONE --js-flags (Chrome keeps the last of a repeated switch), carrying both V8 flags (C5, S1).
  const jsFlags = SCAN_CHROME_FLAGS.filter((f) => f.startsWith('--js-flags='))
  assert.equal(jsFlags.length, 1)
  assert.deepEqual(jsFlags[0].slice('--js-flags='.length).split(' '), ['--jitless', '--max-old-space-size=512'])
  assert.ok(SCAN_CHROME_FLAGS.includes('--disable-webgl'))
  assert.ok(SCAN_CHROME_FLAGS.includes('--disable-site-isolation-trials'))
  // One --disable-features would replace chrome-launcher's own list (Chrome keeps the last).
  assert.equal(SCAN_CHROME_FLAGS.some((f) => f.startsWith('--disable-features')), false)
  for (const file of ['scan-page.mjs', 'job-child.mjs', 'server.mjs']) {
    const src = readFileSync(new URL(`./${file}`, import.meta.url), 'utf8')
    // The only mention allowed is the warning comment in scan-page.mjs, which names the flag
    // without a value.
    assert.equal(/--remote-allow-origins\s*=/.test(src), false, `${file} sets --remote-allow-origins`)
  }
})

test('the user agent is Chrome, with the scanner named at the end (D-S5)', () => {
  const ua = scanUserAgent('Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) HeadlessChrome/158.0.8127.36 Safari/537.36')
  assert.equal(ua, `Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/158.0.8127.36 Safari/537.36 ${SCANNER_TOKEN}`)
  assert.ok(scanUserAgent(undefined).endsWith(SCANNER_TOKEN))
  assert.ok(scanUserAgent('').endsWith(SCANNER_TOKEN))
})

test('only an https homepage on a hostname is scanned', () => {
  assert.deepEqual(checkScanTarget('https://example.com/'), { ok: true, url: 'https://example.com/' })
  assert.deepEqual(checkScanTarget('https://www.example.co.uk/'), { ok: true, url: 'https://www.example.co.uk/' })
  for (const bad of [
    'http://example.com/', 'https://example.com/page', 'https://example.com/?x=1', 'https://example.com/#a',
    'https://example.com:8443/', 'https://user:pw@example.com/', 'https://10.0.0.1/', 'https://[::1]/',
    'https://localhost/', 'ftp://example.com/', 'not a url', '', undefined, `https://${'a'.repeat(300)}.com/`,
  ]) {
    assert.equal(checkScanTarget(bad).ok, false, String(bad))
  }
})

test('media and fonts are refused, pixels and scripts are not', () => {
  assert.equal(shouldFail('Media'), true)
  assert.equal(shouldFail('Font'), true)
  assert.equal(shouldFail('Image'), false)
  assert.equal(shouldFail('Script'), false)
  assert.equal(shouldFail('XHR'), false)
})

test('a request keeps its host and path, never its query, once per host and path', () => {
  const ev = newEvidence()
  addRequest(ev, 'https://www.Google-Analytics.com/g/collect?v=2&tid=G-ABC&cid=123', 'Ping')
  addRequest(ev, 'https://www.google-analytics.com/g/collect?v=2&cid=456', 'Ping')
  addRequest(ev, 'data:image/png;base64,AAAA', 'Image')
  addRequest(ev, 'blob:https://example.com/1234', 'Script')
  addRequest(ev, 'not a url', 'Script')
  assert.deepEqual(ev.requests, [{ host: 'www.google-analytics.com', path: '/g/collect', type: 'Ping', scheme: 'https' }])
  assert.equal(JSON.stringify(ev).includes('cid'), false)
})

test('requests stop at the cap and the rest are counted', () => {
  const ev = newEvidence()
  for (let i = 0; i < SCAN_LIMITS.requests + 25; i++) addRequest(ev, `https://h${i}.example.com/x`, 'Script')
  assert.equal(ev.requests.length, SCAN_LIMITS.requests)
  assert.equal(ev.requestsDropped, 25)
})

test('a cookie is kept without its value, its strings cut, the list capped', () => {
  const { cookies, cookiesDropped } = cookieEvidence([
    { name: '_ga', value: 'GA1.1.123.456', domain: '.example.com', path: '/', expires: 1800000000.5, size: 30,
      httpOnly: false, secure: false, session: false, sameSite: 'Lax' },
    { name: 'sid', value: 'secret', domain: 'example.com', path: '/', expires: -1, session: true, httpOnly: true, secure: true },
    { name: 'x'.repeat(500), value: 'v', domain: 'example.com', path: '/', expires: 0 },
  ])
  assert.equal(cookiesDropped, 0)
  assert.deepEqual(cookies[0], { name: '_ga', domain: '.example.com', path: '/', expires: 1800000000, secure: false, httpOnly: false, sameSite: 'Lax' })
  assert.equal(cookies[1].expires, -1)
  assert.equal(cookies[2].name.length, SCAN_LIMITS.text)
  assert.equal(cookies[2].expires, -1)
  const json = JSON.stringify(cookies)
  assert.equal(json.includes('GA1.1'), false)
  assert.equal(json.includes('secret'), false)
  const many = cookieEvidence(Array.from({ length: SCAN_LIMITS.cookies + 3 }, (_, i) => ({ name: `c${i}` })))
  assert.equal(many.cookies.length, SCAN_LIMITS.cookies)
  assert.equal(many.cookiesDropped, 3)
  assert.deepEqual(cookieEvidence(undefined), { cookies: [], cookiesDropped: 0 })
})

test('the evidence leaves without working state, and the final address without its query', () => {
  const ev = newEvidence()
  ev.page.finalUrl = 'https://www.example.com/en/?utm_source=x#top'
  addRequest(ev, 'https://example.com/', 'Document')
  const out = finishEvidence(ev)
  assert.equal('seen' in out, false)
  assert.equal(out.page.finalUrl, 'https://www.example.com/en/')
  assert.equal(finishEvidence({ ...newEvidence(), page: { finalUrl: 'nope' } }).page.finalUrl, null)
})

test('the page read parses as browser JavaScript and reads booleans only', () => {
  new vm.Script(SCAN_READ_PAGE)
  const context = { window: { dataLayer: [{ secret: 1 }], gtag: () => {} }, location: { origin: 'https://example.com', pathname: '/' } }
  const read = vm.runInNewContext(SCAN_READ_PAGE, context)
  assert.equal(read.globals.dataLayer, true)
  assert.equal(read.globals.gtag, true)
  assert.equal(read.globals.fbq, false)
  assert.ok(Object.values(read.globals).every((v) => typeof v === 'boolean'))
  assert.equal(read.finalUrl, 'https://example.com/')
})

test('the scan image pins a full Chrome version, no older than the Lighthouse pin', () => {
  const scan = readFileSync(new URL('./SCAN_CHROME_VERSION', import.meta.url), 'utf8').trim()
  assert.match(scan, /^\d+\.\d+\.\d+\.\d+$/)
  const lighthouse = readFileSync(new URL('./Dockerfile', import.meta.url), 'utf8').match(/^ARG CHROME_VERSION=(\S+)$/m)[1]
  const major = (v) => Number(v.split('.')[0])
  assert.ok(major(scan) >= major(lighthouse), `scan Chrome ${scan} is older than the Lighthouse pin ${lighthouse}`)
})

test('the caller names the globals; only identifiers, written as data', () => {
  assert.equal(checkGlobals(undefined), SCAN_GLOBALS)
  assert.deepEqual(checkGlobals(['Cookiebot', '__tcfapi', '$x', 'Cookiebot']), ['Cookiebot', '__tcfapi', '$x'])
  for (const bad of [['a b'], ['x;alert(1)'], ['1abc'], ['a'.repeat(65)], [7], 'dataLayer', Array(MAX_GLOBALS + 1).fill('x')]) {
    assert.equal(checkGlobals(bad), null, JSON.stringify(bad).slice(0, 40))
  }
  const expr = scanReadPage(['__tcfapi'])
  new vm.Script(expr)
  const read = vm.runInNewContext(expr, { window: { __tcfapi: () => {} }, location: { origin: 'https://x.example', pathname: '/' } })
  // A value from the vm's own realm: compare its JSON, not its prototype.
  assert.deepEqual(JSON.parse(JSON.stringify(read.globals)), { __tcfapi: true })
})
