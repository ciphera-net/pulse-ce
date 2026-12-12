import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import {
  BLOCKED_URL_PATTERNS, HOST_SPEED_AUDIT_ID, GOOGLE_BENCHMARK_AT_FIT, MAX_HOST_SLOWDOWN, MOBILE_CPU_SLOWDOWN, TARGET_BENCHMARK, assertHostSlowed,
  hostSlowdown, hostSpeedCategory, runFlags,
} from './run-settings.mjs'

// CDP's Network.setBlockedURLs wildcard: `*` matches any sequence, everything else is literal, whole URL.
const blocked = (url) =>
  BLOCKED_URL_PATTERNS.some((p) => new RegExp('^' + p.split('*').map((s) => s.replace(/[.+?^${}()|[\]\\]/g, '\\$&')).join('.*') + '$').test(url))

test("Shopify's Web Pixels Manager is blocked, as Shopify withholds it from Google's test", () => {
  // The two script URLs a Shopify storefront requests from its own domain (shape seen 21-11-2026).
  assert.equal(blocked('https://shop.example/cdn/wpm/b15451528w2c618d7fpfa16f52dm59493539m.js'), true)
  assert.equal(blocked('https://shop.example/cdn/wpm/s15451528w2c618d7fpfa16f52dm59493539m.js'), true)
})

test('nothing else is blocked: not the sandbox host Google loads, not the page, not the Pulse tag', () => {
  for (const url of [
    'https://extensions.shopifycdn.com/cdn/shopifycloud/web-pixels-manager/0.0.1/sandbox/modern/',
    'https://shop.example/cdn/shop/files/logo.png',
    'https://shop.example/cdn/shopifycloud/checkout-web/assets/c1/app.js',
    'https://shop.example/',
    'https://js.ciphera.net/script.js',
    'https://www.googletagmanager.com/gtag/js?id=G-TEST',
    'https://example.com/wpm/app.js',
  ]) {
    assert.equal(blocked(url), false, `${url} would be blocked`)
  }
})

test('mobile carries the calibrated CPU slowdown; desktop keeps its preset untouched', () => {
  const mobile = runFlags('mobile', 9222, ['performance'])
  assert.deepEqual(mobile.throttling, { cpuSlowdownMultiplier: MOBILE_CPU_SLOWDOWN })
  const desktop = runFlags('desktop', 9222, ['performance'])
  assert.equal('throttling' in desktop, false, 'a desktop throttling override would reprice every desktop score')
})

test('both strategies block the same URLs and pass port and categories through', () => {
  for (const strategy of ['mobile', 'desktop']) {
    const f = runFlags(strategy, 4321, ['performance', 'seo'])
    assert.equal(f.port, 4321)
    assert.deepEqual(f.onlyCategories, ['performance', 'seo'])
    assert.deepEqual(f.blockedUrlPatterns, [...BLOCKED_URL_PATTERNS])
    assert.equal(f.output, 'json')
  }
})

test('the slowdowns are sane numbers, and the flags never alias the shared constants', () => {
  assert.ok(Number.isFinite(MOBILE_CPU_SLOWDOWN) && MOBILE_CPU_SLOWDOWN >= 1 && MOBILE_CPU_SLOWDOWN <= 4)
  // Google's machines benchmarked 364 to 1,346 per report from 21-11 to 11-12-2026 (median 811); the fitted target
  // sits near it, never a different order of magnitude.
  assert.ok(Number.isFinite(GOOGLE_BENCHMARK_AT_FIT) && GOOGLE_BENCHMARK_AT_FIT >= 300 && GOOGLE_BENCHMARK_AT_FIT <= 3000)
  assert.ok(Number.isFinite(TARGET_BENCHMARK) && TARGET_BENCHMARK >= GOOGLE_BENCHMARK_AT_FIT / 2 && TARGET_BENCHMARK <= GOOGLE_BENCHMARK_AT_FIT * 2)
  assert.ok(Number.isFinite(MAX_HOST_SLOWDOWN) && MAX_HOST_SLOWDOWN >= 4 && MAX_HOST_SLOWDOWN <= 16)
  const f = runFlags('mobile', 1, ['performance'])
  f.blockedUrlPatterns.push('*')
  assert.deepEqual(runFlags('mobile', 1, ['performance']).blockedUrlPatterns, [...BLOCKED_URL_PATTERNS])
})

test('the slowdown brings any host to the target speed: host benchmark over the target', () => {
  // Today's hosts (3,266 to 3,501 in December) and the 21-11 host (~2,360): each lands on PageSpeed's speed.
  for (const host of [2360, 3266, 3501, 6000]) {
    const rate = hostSlowdown(host)
    assert.ok(Math.abs(host / rate - TARGET_BENCHMARK) < 5, `host ${host} slowed ${rate}x runs at ${host / rate}`)
  }
  // Two decimals, as recorded in the report.
  assert.equal(hostSlowdown(3333), Math.round((3333 / TARGET_BENCHMARK) * 100) / 100)
})

test('a host at or below the target speed is never sped up, and an absurd benchmark is capped', () => {
  assert.equal(hostSlowdown(TARGET_BENCHMARK), 1)
  assert.equal(hostSlowdown(TARGET_BENCHMARK / 2), 1)
  assert.equal(hostSlowdown(1), 1)
  assert.equal(hostSlowdown(TARGET_BENCHMARK * MAX_HOST_SLOWDOWN * 10), MAX_HOST_SLOWDOWN)
  // Control: just under the cap is not capped.
  assert.ok(hostSlowdown(TARGET_BENCHMARK * (MAX_HOST_SLOWDOWN - 1)) < MAX_HOST_SLOWDOWN)
})

test('a benchmark that is not a positive number fails the run instead of loading at an unknown speed', () => {
  for (const bad of [undefined, null, NaN, Infinity, 0, -800, '3200', {}]) {
    assert.throws(() => hostSlowdown(bad), /host benchmark unusable/, `${String(bad)} was accepted`)
  }
  assert.doesNotThrow(() => hostSlowdown(3200)) // control
})

test('a mobile report without its recorded slowdown is refused; desktop is not checked', () => {
  const report = (details) => ({ audits: { [HOST_SPEED_AUDIT_ID]: { id: HOST_SPEED_AUDIT_ID, details } } })
  assert.doesNotThrow(() => assertHostSlowed(report({ type: 'debugdata', rate: 4.2, benchmark: 3360 }), 'mobile'))
  assert.doesNotThrow(() => assertHostSlowed(report({ type: 'debugdata', rate: 1, benchmark: 700 }), 'mobile'))
  // What Lighthouse leaves when the gatherer failed: the audit errored, no details; or no audit at all.
  assert.throws(() => assertHostSlowed({ audits: { [HOST_SPEED_AUDIT_ID]: { id: HOST_SPEED_AUDIT_ID, scoreDisplayMode: 'error' } } }, 'mobile'), /not slowed/)
  assert.throws(() => assertHostSlowed({ audits: {} }, 'mobile'), /not slowed/)
  assert.throws(() => assertHostSlowed(report({ type: 'debugdata', rate: 0 }), 'mobile'), /not slowed/)
  assert.throws(() => assertHostSlowed(undefined, 'mobile'), /not slowed/)
  assert.doesNotThrow(() => assertHostSlowed({ audits: {} }, 'desktop'))
})

test("a report whose load itself failed goes back as it is, so the check keeps the page's own failure", () => {
  // What Lighthouse returns when the page does not load: runtimeError set, no gatherer's artifact, every audit errored.
  const failed = {
    runtimeError: { code: 'ERRORED_DOCUMENT_REQUEST', message: 'status code 404' },
    audits: { [HOST_SPEED_AUDIT_ID]: { scoreDisplayMode: 'error' } },
  }
  assert.doesNotThrow(() => assertHostSlowed(failed, 'mobile'))
  // Control: the same report without the runtimeError is refused.
  assert.throws(() => assertHostSlowed({ audits: failed.audits }, 'mobile'), /not slowed/)
})

test('the host-speed audit is kept at weight 0, so it is gathered and the score does not move', () => {
  const refs = hostSpeedCategory().performance.auditRefs
  assert.deepEqual(refs, [{ id: HOST_SPEED_AUDIT_ID, weight: 0 }])
})

test('job-child slows the CPU for the real load only and wires the config into every run', () => {
  // job-child.mjs imports Lighthouse, which CI's runner step does not install, so it is read as text.
  const src = readFileSync(new URL('./job-child.mjs', import.meta.url), 'utf8')
  const start = src.match(/async startSensitiveInstrumentation\(context\) \{([\s\S]*?)\n  \}/)
  const stop = src.match(/async stopSensitiveInstrumentation\(context\) \{([\s\S]*?)\n  \}/)
  assert.ok(start && /const rate = hostSlowdown\(benchmark\)/.test(start[1]), "the rate is not this host's")
  assert.ok(start && /const benchmark = context\.baseArtifacts\.BenchmarkIndex/.test(start[1]), 'the rate does not read the benchmark')
  assert.ok(start && /setCPUThrottlingRate', \{ rate \}/.test(start[1]), 'the load is not slowed')
  assert.ok(stop && /setCPUThrottlingRate', \{ rate: 1 \}/.test(stop[1]), 'the slowdown outlives the load')
  assert.match(src, /id: HOST_SPEED_AUDIT_ID,[\s\S]*?requiredArtifacts: \['HostSpeed'\]/)
  assert.match(src, /const config = runConfig\(strategy\)/)
  // Every report is checked for its recorded slowdown before it leaves the runner.
  assert.match(src, /if \(!result \|\| !result\.lhr\) throw new Error\('lighthouse returned no result'\)\n\s+assertHostSlowed\(result\.lhr, strategy\)/)
  assert.match(src, /details: \{ type: 'debugdata', rate, benchmark \}/)
  assert.match(src, /categories: hostSpeedCategory\(\)/)
  // Desktop is the shipped preset, untouched: the slowdown overshot PageSpeed there.
  assert.match(src, /if \(strategy === 'desktop'\) return desktopConfig/)
})
