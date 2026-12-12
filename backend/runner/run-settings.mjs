// ---------------------------------------------------------------------------
// What a /run asks of Lighthouse beyond its stock configs (21-11-2026).
//
// Pulse's Performance score is held against Google's PageSpeed Insights, so it
// should read the way PageSpeed's does. Once the engine is PageSpeed's own
// (Lighthouse and Chrome pinned in the Dockerfile), two differences remain, and
// these settings remove them:
//
// 1. Shopify's Web Pixels Manager is not loaded. Shopify serves Google's test a
//    page without it, and so without every app and custom pixel it loads (Google
//    Ads, GA4, Facebook and the rest). Measured 21-11-2026: on 8 of 8 Shopify
//    stores Google's test made no /cdn/wpm/ request, while a visitor's page
//    requests it within the first second. A store whose tags all load through
//    the pixel manager read 43 mobile / 69 desktop here against PageSpeed's
//    77 / 98. The path is Shopify's own, so no other platform is touched. ONLY
//    /cdn/wpm/: Google's test does now and then request the pixel sandboxes'
//    host (extensions.shopifycdn.com), and blocking that would move us away from
//    PageSpeed, not towards it.
//
// 2. On mobile, the page loads as slowly as on PageSpeed's machines. Lighthouse
//    simulates a phone from the OBSERVED load: whatever started before the real
//    first paint is taken as needed for it, so the load must happen in the order
//    it happens on Google's machines. HostSpeed (job-child.mjs) slows the page's
//    CPU in Chrome for the real load only, by host / TARGET_BENCHMARK: the runner
//    measures its own host on every run (Lighthouse's benchmark, taken just before
//    the load) and runs the page at the speed that reproduces Google's loads,
//    whatever node it lands on. PageSpeed simulates about 1x on top of its slow
//    machines (its blocking times are far below what 4x on that host gives), so
//    the simulation then uses MOBILE_CPU_SLOWDOWN, not Lighthouse's default 4x.
//    Desktop keeps its preset and no slowdown: every slowdown made it match
//    PageSpeed worse (21-11 and 12-12).
//
//    History. 21-11-2026: a fixed 3x, fitted on a host benchmarking ~2,360 (ten
//    sites, median gap 1.2 points), so ~790. By December the runner's hosts
//    benchmarked 3,266 to 3,501 and the same 3x meant ~1,130; on Lighthouse 13.6.0
//    two monitored sites read ~10 points under PageSpeed on mobile
//    (an internal note). 12-12-2026:
//    Lighthouse 13.7.0 / Chrome 158, PageSpeed's engine since 08-12, and a
//    slowdown that follows the host to a target fitted on 40 monitored sites
//    (an internal note).
//
// Each is a measured choice and a step in every site's chart. Change any of them
// only with a fresh comparison against PageSpeed:
// an internal note
// ---------------------------------------------------------------------------

/** URL patterns Chrome refuses during a /run (CDP Network.setBlockedURLs: `*` matches anything). */
export const BLOCKED_URL_PATTERNS = Object.freeze(['*/cdn/wpm/*'])

/**
 * The host speed, as Lighthouse's benchmarkIndex, that a mobile page load runs at: the speed at which a Lighthouse
 * 13.7.0 load reproduces PageSpeed's on Google's machines. Fitted on 12-12-2026 in lab copies of the runner on 40
 * monitored sites against PageSpeed's reports of the same night: on the pages with real script work, blocking time
 * matched Google's at ~1,010 (ours over Google's: 1.59 at 800, 1.14 at 950, 0.84 at 1,100), and the two sites that
 * read low before came within 3 points at 950 (a fixed 3x, ~1,130 here, put one 11 over). Google's own machines
 * benchmarked a median of GOOGLE_BENCHMARK_AT_FIT then; the equivalent speed here is higher, measured rather than
 * derived. When Google changes its machines, PulsePageSpeedMachineSpeedChanged fires (their 3-day average leaves ±35%
 * of GOOGLE_BENCHMARK_AT_FIT): re-fit both values with the lab sweep (Infra/docs/runbooks/pagespeed-engine-drift.md).
 */
export const TARGET_BENCHMARK = 1000

/** Google's PageSpeed machines at the fit: the median benchmarkIndex of their reports, 21-11 to 11-12-2026. */
export const GOOGLE_BENCHMARK_AT_FIT = 811

/** The largest slowdown a run may apply. A host benchmark eight times the target is a broken measurement. */
export const MAX_HOST_SLOWDOWN = 8

/**
 * Chrome's CPU slowdown for a mobile page load (Emulation.setCPUThrottlingRate) on a host whose Lighthouse benchmark is
 * `benchmarkIndex`, so the page runs at TARGET_BENCHMARK. Never below 1: a slower host is not sped up.
 * A benchmark that is not a positive number throws: a run that cannot be calibrated fails, it is never stored at an
 * unknown speed.
 * @param {unknown} benchmarkIndex
 * @returns {number}
 */
export function hostSlowdown(benchmarkIndex) {
  if (typeof benchmarkIndex !== 'number' || !Number.isFinite(benchmarkIndex) || benchmarkIndex <= 0) {
    throw new Error(`host benchmark unusable (${String(benchmarkIndex)}): the run cannot be slowed to its target speed`)
  }
  const rate = Math.min(MAX_HOST_SLOWDOWN, Math.max(1, benchmarkIndex / TARGET_BENCHMARK))
  return Math.round(rate * 100) / 100
}

/** The simulated mobile CPU slowdown on top of that (Lighthouse's default is 4). */
export const MOBILE_CPU_SLOWDOWN = 1

/** The id of the unscored audit that keeps the HostSpeed gatherer in the run (hidden from customers in parse.go). */
export const HOST_SPEED_AUDIT_ID = 'pulse-host-speed'

/**
 * Throws unless a mobile report records the slowdown its load ran at. Lighthouse catches a gatherer's error and goes on
 * (core/gather/runner-helpers.js), so a HostSpeed that could not slow the CPU would still yield a complete report,
 * measured at the host's full speed and stored like any other. Desktop has no slowdown and is not checked. Neither is a
 * report whose load itself failed (`runtimeError`: DNS, an error status, no first paint): Lighthouse keeps no
 * gatherer's artifact then, and that report goes back as it is, so the check keeps the page's own failure.
 * @param {any} lhr
 * @param {'mobile'|'desktop'} strategy
 */
export function assertHostSlowed(lhr, strategy) {
  if (strategy !== 'mobile' || lhr?.runtimeError) return
  const rate = lhr?.audits?.[HOST_SPEED_AUDIT_ID]?.details?.rate
  if (typeof rate !== 'number' || !Number.isFinite(rate) || rate < 1) {
    throw new Error("the page load was not slowed to PageSpeed's speed: the report records no host slowdown")
  }
}

/**
 * Lighthouse flags for one /run. Mobile stays Lighthouse's default config and desktop its desktop preset; these
 * flags are the only overrides.
 * @param {'mobile'|'desktop'} strategy
 * @param {number} port Chrome's debugging port
 * @param {string[]} categories
 */
export function runFlags(strategy, port, categories) {
  const flags = {
    port,
    output: 'json',
    logLevel: 'error',
    onlyCategories: [...categories],
    blockedUrlPatterns: [...BLOCKED_URL_PATTERNS],
  }
  if (strategy === 'mobile') flags.throttling = { cpuSlowdownMultiplier: MOBILE_CPU_SLOWDOWN }
  return flags
}

/**
 * The config fragment that keeps the HostSpeed gatherer on a mobile run: `onlyCategories` drops every audit outside
 * the selected categories, and with it the artifact the audit requires, so the audit sits in performance with
 * weight 0 (gathered, and the score is unchanged).
 */
export function hostSpeedCategory() {
  return { performance: { auditRefs: [{ id: HOST_SPEED_AUDIT_ID, weight: 0 }] } }
}
