import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import {
  PICTURE_CHROME_FLAGS, PICTURE_VIEWPORT, PICTURE_WEBP_QUALITY, PICTURE_LIMITS, PICTURES_BEFORE_EXIT, PICTURE_TOKEN,
  pictureUserAgent, checkPictureTarget, finalPageProblem, proxiedFinalPageProblem, finalPageRule,
} from './picture-page.mjs'
import { servedPaths, TOKEN_ENV, SCANNER_TOKEN } from './scan-page.mjs'
import { deriveBudget } from './budget.mjs'

test('the picture runner serves /picture and nothing else, and no other runner serves it', () => {
  assert.deepEqual(servedPaths('picture'), ['/picture'])
  assert.equal(servedPaths('lighthouse').includes('/picture'), false)
  assert.equal(servedPaths('scan').includes('/picture'), false)
  assert.equal(servedPaths('picture').includes('/scan'), false)
  assert.equal(servedPaths('picture').includes('/capture'), false)
})

test('each runner reads a token of its own name (review C1)', () => {
  const names = Object.values(TOKEN_ENV)
  assert.equal(new Set(names).size, names.length)
  assert.equal(TOKEN_ENV.picture, 'PICTURE_RUNNER_TOKEN')
})

test('the picture hardens Chrome as the scan does, and keeps site isolation on', () => {
  // ONE --js-flags (Chrome keeps the last of a repeated switch), carrying both V8 flags.
  const jsFlags = PICTURE_CHROME_FLAGS.filter((f) => f.startsWith('--js-flags='))
  assert.equal(jsFlags.length, 1)
  assert.deepEqual(jsFlags[0].slice('--js-flags='.length).split(' '), ['--jitless', '--max-old-space-size=512'])
  assert.ok(PICTURE_CHROME_FLAGS.includes('--disable-webgl'))
  assert.ok(PICTURE_CHROME_FLAGS.includes('--disable-3d-apis'))
  // The scan turns isolation off to read an iframe's requests; a picture reads none, so it stays on.
  assert.equal(PICTURE_CHROME_FLAGS.includes('--disable-site-isolation-trials'), false)
  // One --disable-features would replace chrome-launcher's own list (Chrome keeps the last).
  assert.equal(PICTURE_CHROME_FLAGS.some((f) => f.startsWith('--disable-features')), false)
  const src = readFileSync(new URL('./picture-page.mjs', import.meta.url), 'utf8')
  assert.equal(/--remote-allow-origins\s*=/.test(src), false)
  // And the picture's job launches Chrome with them, not with the Lighthouse runner's bare flags.
  const job = readFileSync(new URL('./job-child.mjs', import.meta.url), 'utf8')
  const start = job.indexOf('async function runPicture(url) {')
  assert.ok(start > 0, 'runPicture is where this test looks for it')
  assert.match(job.slice(start, start + 200), /launchChrome\(PICTURE_CHROME_FLAGS\)/)
})

test('the user agent is Chrome, with the picture named at the end', () => {
  const ua = pictureUserAgent('Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) HeadlessChrome/158.0.8127.36 Safari/537.36')
  assert.equal(ua, `Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/158.0.8127.36 Safari/537.36 ${PICTURE_TOKEN}`)
  assert.ok(pictureUserAgent(undefined).endsWith(PICTURE_TOKEN))
  assert.notEqual(PICTURE_TOKEN, SCANNER_TOKEN)
})

test('only an https home page on a hostname is drawn', () => {
  assert.deepEqual(checkPictureTarget('https://example.com/'), { ok: true, url: 'https://example.com/' })
  assert.deepEqual(checkPictureTarget('https://www.example.co.uk/'), { ok: true, url: 'https://www.example.co.uk/' })
  for (const bad of [
    'http://example.com/', 'https://example.com/page', 'https://example.com/?x=1', 'https://example.com/#a',
    'https://example.com:8443/', 'https://user:pw@example.com/', 'https://10.0.0.1/', 'https://[::1]/',
    'https://localhost/', 'ftp://example.com/', 'not a url', '', undefined, null, 42, `https://${'a'.repeat(300)}.com/`,
  ]) {
    assert.equal(checkPictureTarget(bad).ok, false, String(bad))
  }
})

// The final pages the rule without the proxy has always decided on, and its answers: the cases of the test below, kept
// here so the Cloud test after it can run the very same ones.
const ok = { url: 'https://www.example.com/en/', remoteIP: '93.184.215.14', moved: false }
const CLOUD_CASES = [
  [ok, null],
  [{ ...ok, url: 'http://example.com/' }, null], // a site that ends on http is still a site
  [{ ...ok, remoteIP: '[2606:2800:21f:cb07:6820:80da:af6b:8b2c]' }, null],
  [{ ...ok, remoteIP: '2606:2800:21f:cb07:6820:80da:af6b:8b2c' }, null],
  // The page the reviewer named: the runner's own server, reached by a redirect.
  [{ ...ok, url: 'http://127.0.0.1:8086/healthz', remoteIP: '127.0.0.1' }, 'an address, not a name'],
  [{ ...ok, url: 'http://2130706433:8086/' }, 'an address, not a name'], // the parser writes it 127.0.0.1
  [{ ...ok, url: 'http://0x7f.1/' }, 'an address, not a name'],
  [{ ...ok, url: 'http://[::1]:8086/' }, 'an address, not a name'],
  [{ ...ok, url: 'https://93.184.215.14/' }, 'an address, not a name'], // even a public one: a site has a name
  [{ ...ok, url: 'http://localhost:8086/' }, 'a local name'],
  [{ ...ok, url: 'http://LOCALHOST./' }, 'a local name'],
  [{ ...ok, url: 'http://runner.localhost/' }, 'a local name'],
  // A public-looking name that Chrome reached on a local address: what no host check can see.
  [{ ...ok, url: 'http://127-0-0-1.nip.io:8086/', remoteIP: '127.0.0.1' }, 'not a public address'],
  [{ ...ok, remoteIP: '10.5.1.7' }, 'not a public address'],
  [{ ...ok, remoteIP: '169.254.169.254' }, 'not a public address'],
  [{ ...ok, remoteIP: '[::1]' }, 'not a public address'],
  [{ ...ok, remoteIP: '::ffff:127.0.0.1' }, 'not a public address'],
  [{ ...ok, remoteIP: 'not an address' }, 'not a public address'],
  [{ ...ok, remoteIP: '' }, 'no address'],
  [{ ...ok, remoteIP: undefined }, 'no address'],
  [{ ...ok, url: 'about:blank' }, 'not a web page'],
  [{ ...ok, url: 'chrome-error://chromewebdata/' }, 'not a web page'],
  [{ ...ok, url: 'data:text/html,hi' }, 'not a web page'],
  [{ ...ok, url: 'file:///etc/passwd' }, 'not a web page'],
  [{ ...ok, url: 'not a url' }, 'not a web page'],
  [{ ...ok, moved: true }, 'moved while drawn'],
  [{ ...ok, moved: undefined }, 'moved while drawn'],
  [{ url: undefined, remoteIP: '93.184.215.14', moved: false }, 'no final page'],
  [undefined, 'no final page'],
  [null, 'no final page'],
]

test('a picture leaves the runner only when the visit ended on a public site, unchanged while drawn', () => {
  for (const [final, reason] of CLOUD_CASES) assert.equal(finalPageProblem(final), reason, JSON.stringify(final))
})

test("Cloud's decisions are unchanged: without the egress proxy the runner applies finalPageProblem itself", () => {
  // Cloud sets no RUNNER_EGRESS_PROXY; anything but the exact value "on" leaves the proxy off.
  for (const env of [{}, { RUNNER_EGRESS_PROXY: '' }, { RUNNER_EGRESS_PROXY: 'off' }, { RUNNER_EGRESS_PROXY: 'ON' }]) {
    const rule = finalPageRule(env)
    assert.equal(rule, finalPageProblem, JSON.stringify(env))
    for (const [final, reason] of CLOUD_CASES) assert.equal(rule(final), reason, JSON.stringify(final))
  }
  assert.equal(finalPageRule({ RUNNER_EGRESS_PROXY: 'on' }), proxiedFinalPageProblem)
  // The job reports Cloud's final page as it always has; the proxy's fields are added only when its proxy is on.
  const job = readFileSync(new URL('./job-child.mjs', import.meta.url), 'utf8')
  const run = job.slice(job.indexOf('async function runPicture(url) {'), job.indexOf('// --- the job loop'))
  assert.match(run, /final: \{ url: after\.url, remoteIP: drawn\.remoteIP, moved: before\.loaderId !== after\.loaderId \}/)
  const added = run.match(/(?:picture\.final\.\w+ =|ports\.set\()/g) || []
  assert.deepEqual(added, ['ports.set(', 'picture.final.remotePort =', 'picture.final.proxy ='])
  assert.match(run, /if \(egressProxy\) ports\.set\(/)
  assert.match(run, /if \(egressProxy\) \{\n\s+const proxy = await egressProxy[\s\S]*?picture\.final\.remotePort =[\s\S]*?picture\.final\.proxy =/)
})

// The proxy mode's evidence, as a job reports it: Chrome took the page from this job's proxy (127.0.0.1 and its port),
// and the proxy connected to a public address for the page's host.
const viaProxy = {
  url: 'https://www.example.com/en/', remoteIP: '127.0.0.1', remotePort: 41234, moved: false,
  proxy: { port: 41234, addresses: ['93.184.215.14'] },
}
// Every reason either rule gives: fixed words, never an address.
const REASONS = ['no final page', 'moved while drawn', 'not a web page', 'a local name', 'an address, not a name',
  'no address', 'not a public address', 'not through the proxy', 'no proxy record']

test('with the egress proxy, a page leaves when it came through this job\'s proxy from a public address', () => {
  assert.equal(proxiedFinalPageProblem(viaProxy), null)
  assert.equal(proxiedFinalPageProblem({ ...viaProxy, url: 'http://example.com/' }), null)
  assert.equal(proxiedFinalPageProblem({ ...viaProxy, proxy: { port: 41234, addresses: ['2606:2800:21f:cb07:6820:80da:af6b:8b2c'] } }), null)
  // Two public addresses for one host (a name served from several): both were checked, both are public.
  assert.equal(proxiedFinalPageProblem({ ...viaProxy, proxy: { port: 41234, addresses: ['93.184.215.14', '93.184.215.15'] } }), null)
})

test('with the egress proxy, a page from any other endpoint is refused', () => {
  for (const final of [
    { ...viaProxy, remoteIP: '93.184.215.14', remotePort: 443 }, // around the proxy, straight from a site
    { ...viaProxy, remotePort: 8086 }, // loopback, but the runner's own server and not the proxy
    { ...viaProxy, remotePort: 41235 }, // another port on loopback
    { ...viaProxy, remoteIP: '[::1]' }, // the proxy listens on 127.0.0.1 only
    { ...viaProxy, remoteIP: '::ffff:127.0.0.1' },
    { ...viaProxy, remoteIP: '' },
    { ...viaProxy, remotePort: undefined },
    { ...viaProxy, remotePort: '41234' },
    { ...viaProxy, proxy: undefined },
    { ...viaProxy, proxy: { addresses: ['93.184.215.14'] } },
    { ...viaProxy, proxy: { port: 0, addresses: ['93.184.215.14'] }, remotePort: 0 },
  ]) {
    assert.equal(proxiedFinalPageProblem(final), 'not through the proxy', JSON.stringify(final))
  }
})

test('with the egress proxy, a page whose host the proxy has no record of is refused', () => {
  for (const addresses of [[], undefined, null, 'not a list']) {
    assert.equal(proxiedFinalPageProblem({ ...viaProxy, proxy: { port: 41234, addresses } }), 'no proxy record', String(addresses))
  }
})

test('with the egress proxy, a page whose recorded address is not public is refused', () => {
  for (const addresses of [
    ['127.0.0.1'], ['10.0.0.5'], ['169.254.169.254'], ['192.168.1.1'], ['::1'], ['::ffff:127.0.0.1'], ['fd00::1'],
    ['93.184.215.14', '10.0.0.5'], // one private address among public ones
    [''], [42], ['not an address'],
  ]) {
    assert.equal(proxiedFinalPageProblem({ ...viaProxy, proxy: { port: 41234, addresses } }), 'not a public address',
      JSON.stringify(addresses))
  }
})

test("with the egress proxy, every other rule stays: a name, not an address or a local name, a web page, unmoved", () => {
  const refused = [
    [{ ...viaProxy, url: 'http://localhost:8086/' }, 'a local name'],
    [{ ...viaProxy, url: 'http://runner.localhost/' }, 'a local name'],
    [{ ...viaProxy, url: 'http://93.184.215.14/' }, 'an address, not a name'],
    [{ ...viaProxy, url: 'http://[::1]:8086/' }, 'an address, not a name'],
    [{ ...viaProxy, url: 'about:blank' }, 'not a web page'],
    [{ ...viaProxy, url: 'chrome-error://chromewebdata/' }, 'not a web page'],
    [{ ...viaProxy, moved: true }, 'moved while drawn'],
    [{ ...viaProxy, moved: undefined }, 'moved while drawn'],
    [{ ...viaProxy, url: undefined }, 'no final page'],
    [undefined, 'no final page'],
    [null, 'no final page'],
  ]
  for (const [final, reason] of refused) assert.equal(proxiedFinalPageProblem(final), reason, JSON.stringify(final))
  // And no answer of either rule names an address: every reason is one of the fixed ones.
  const answers = [...CLOUD_CASES.map(([f]) => finalPageProblem(f)), ...refused.map(([f]) => proxiedFinalPageProblem(f))]
  for (const a of answers) assert.ok(a === null || REASONS.includes(a), String(a))
})

test('the picture branch of server.mjs decides with the final page and never sends it on', () => {
  const src = readFileSync(new URL('./server.mjs', import.meta.url), 'utf8')
  const start = src.indexOf("if (mode === 'picture') {")
  const end = src.indexOf("if (mode === 'verify') {", start)
  assert.ok(start > 0 && end > start, 'the picture branch is where this test looks for it')
  const branch = src.slice(start, end).split('\n').map((l) => l.replace(/\/\/.*$/, '')).join('\n')
  const decide = branch.indexOf('const problem = pictureProblem(picture.final)')
  // The rule is the one RUNNER_EGRESS_PROXY selects (finalPageRule), read once like the server's other settings.
  assert.match(src, /^const pictureProblem = finalPageRule\(process\.env\)$/m)
  const refuse = branch.indexOf("if (problem) {")
  const answer = branch.indexOf('send(res, 200, { picture: answer })')
  assert.ok(decide > 0 && refuse > decide && answer > refuse, 'the decision comes before the only answer with a picture')
  assert.match(branch, /const answer = \{ data: picture\.data, width: picture\.width, height: picture\.height, status: picture\.status \}/)
  assert.equal((branch.match(/send\(res, 200/g) || []).length, 1, 'one answer with a picture')
  assert.equal(/\bfinal\b(?!PageProblem)/.test(branch.replace('picture.final', '')), false, 'the final page is read only by the decision')
  // And the job reports it: the main frame's document as drawn, and whether it changed.
  const job = readFileSync(new URL('./job-child.mjs', import.meta.url), 'utf8')
  const run = job.slice(job.indexOf('async function runPicture(url) {'))
  assert.match(run, /final: \{ url: after\.url, remoteIP: drawn\.remoteIP, moved: before\.loaderId !== after\.loaderId \}/)
})

test('a picture is the first screen only, small, and quick', () => {
  assert.deepEqual(PICTURE_VIEWPORT, { width: 1280, height: 800, deviceScaleFactor: 1, mobile: false })
  assert.equal(PICTURE_WEBP_QUALITY, 70)
  // The load wait and the settle fit inside the picture's own budget, with room for Chrome's start.
  assert.ok(PICTURE_LIMITS.loadEventMs + PICTURE_LIMITS.settleMs + 5_000 <= PICTURE_LIMITS.budgetMs)
  assert.equal(PICTURES_BEFORE_EXIT, 100)
})

test("the picture runner manifest's time budget is consistent (budget.mjs)", () => {
  // The values Infra's picture-runner.yaml sets: a picture is bounded at 25 s inside the job, so the run ceiling is
  // the outer deadline only. Worst case 30 + 35 = 65 s; drain 70 s; grace 85 s.
  const b = deriveBudget({
    LAUNCH_TIMEOUT_MS: '30000', RUN_TIMEOUT_MS: '35000', SHUTDOWN_GRACE_MS: '70000', CLIENT_BUDGET_MS: '75000',
    MAX_QUEUE: '2', TERMINATION_GRACE_SECONDS: '85',
  })
  assert.deepEqual(b.problems, [])
  assert.ok(PICTURE_LIMITS.budgetMs < b.runTimeoutMs, 'the job budget sits inside the outer deadline')
})

test('the picture branch of server.mjs never logs or answers with the address', () => {
  const src = readFileSync(new URL('./server.mjs', import.meta.url), 'utf8')
  const start = src.indexOf("if (mode === 'picture') {")
  const end = src.indexOf('const target = typeof body.url', start)
  assert.ok(start > 0 && end > start, 'the picture branch is where this test looks for it')
  // The code only: its comments may name what they warn about.
  const branch = src.slice(start, end).split('\n').map((l) => l.replace(/\/\/.*$/, '')).join('\n')
  // The address enters the branch as body.url and leaves only for the job (checked.url); no other name for it.
  assert.equal(/\bhost\b/.test(branch), false, 'the picture branch names a host')
  const urls = branch.match(/[\w.]*\burl\b/g) || []
  for (const u of urls) assert.ok(['body.url', 'checked.url'].includes(u), `the picture branch uses ${u}`)
  // Every log line in the branch is one of its fixed lines.
  const logs = branch.match(/log\('(?:info|warn|error)', '[^']*'/g) || []
  assert.deepEqual(logs.map((l) => l.split("'")[3]).sort(),
    ['picture complete', 'picture failed', 'refused picture page', 'refused picture target'])
})
