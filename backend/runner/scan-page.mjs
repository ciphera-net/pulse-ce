// The site scan's pure parts (18-11-2026): what the scan runner accepts, how its Chrome is
// started, and what it keeps from a page. The CDP flow is runScan in job-child.mjs.
// Design: an internal note (§3.2).
// Review: an internal note (C1, C2, C5, C8).
//
// The runner MEASURES and pulse-backend DECIDES: everything here is evidence (names, hosts, paths),
// never a verdict, and never a value. A cookie's value, a request body, a query string and the
// page's text do not leave this process.

// --- the modes ---------------------------------------------------------------

// One image, three Deployments (review C1): the Lighthouse runner serves the customer jobs and never
// /scan or /picture; the scan runner serves /scan and nothing else; the picture runner (05-12-2026,
// picture-page.mjs) serves /picture and nothing else. RUNNER_MODE picks; anything else is refused at
// boot rather than guessed.
export const RUNNER_MODES = {
  lighthouse: ['/run', '/capture', '/pdf', '/verify'],
  scan: ['/scan'],
  picture: ['/picture'],
}

/** The POST paths a runner in `mode` serves, or null for a mode that does not exist. */
export function servedPaths(mode) {
  return Object.hasOwn(RUNNER_MODES, mode) ? RUNNER_MODES[mode] : null
}

// The token each mode reads. One name per mode, so a pod handed another mode's token by a manifest
// slip boots without one and refuses to start, instead of quietly holding a credential that opens
// another runner's jobs.
export const TOKEN_ENV = {
  lighthouse: 'LIGHTHOUSE_RUNNER_TOKEN',
  scan: 'SCAN_RUNNER_TOKEN',
  picture: 'PICTURE_RUNNER_TOKEN',
}

// After this many scans the scan process drains and exits, and Kubernetes starts a fresh container
// (review C7): a page that ever got code running in this process keeps it for at most this long.
export const SCANS_BEFORE_EXIT = 100

// --- the browser ---------------------------------------------------------------

// Added to the runner's own flags in scan mode only (review C5). --jitless turns off V8's JIT
// compilers and WebAssembly, which most Chrome exploits need; scripts still run, only slower.
// --max-old-space-size=512 caps a page's JavaScript heap (review §10, S1): a page that piles up
// objects crashes its own renderer there, far below the container's limit, while real homepages use
// a small part of it. Memory outside that heap (array buffers, images) is the watch in
// memory-watch.mjs. Both V8 flags sit in ONE --js-flags: Chrome keeps only the last of a repeated
// switch, so a second --js-flags would silently drop --jitless.
// Lighthouse never gets these: they would change what it measures.
// 🔴 Never add --remote-allow-origins here or anywhere (review C2): it is what lets a page open
// Chrome's DevTools socket on 127.0.0.1, which no NetworkPolicy sees.
// --disable-site-isolation-trials keeps every frame in the page's process, so the requests of a
// third-party iframe (an ad, an embed, a consent tool) pass through the page's own Fetch and Network
// domains and are seen. Site isolation protects one site's data from another inside a profile; a
// scan's profile is fresh, holds nothing and is deleted after the scan, and the pod is the boundary.
export const SCAN_CHROME_FLAGS = [
  '--js-flags=--jitless --max-old-space-size=512',
  '--disable-webgl',
  '--disable-3d-apis',
  '--disable-site-isolation-trials',
]

export const SCANNER_TOKEN = 'PulseSiteScanner/1.0 (+https://pulse.ciphera.net/tools/cookie-scanner)'

/**
 * The user agent a scan sends (ruling D-S5, 18-11-2026): Chrome's own, with the headless
 * shell's "HeadlessChrome" read as the Chrome it is, and the scanner named at the end so a site
 * owner can see who loaded the page and block the scanner alone.
 */
export function scanUserAgent(browserUserAgent) {
  return namedUserAgent(browserUserAgent, SCANNER_TOKEN)
}

/**
 * Chrome's own user agent with the headless shell's "HeadlessChrome" read as the Chrome it is, and `token`
 * at the end. The scan and the picture (picture-page.mjs) each name themselves with it.
 */
export function namedUserAgent(browserUserAgent, token) {
  const base = typeof browserUserAgent === 'string' && browserUserAgent.trim()
    ? browserUserAgent.trim().replace('HeadlessChrome/', 'Chrome/')
    : 'Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome Safari/537.36'
  return `${base} ${token}`
}

// --- the target ----------------------------------------------------------------

const IPV4_LITERAL = /^\d{1,3}(\.\d{1,3}){3}$/

/**
 * The scan runner loads one kind of address only: https, a hostname, the path "/". pulse-backend
 * builds it from the host it checked; this refuses anything else, so a bug or a forged call there
 * cannot widen what the browser is pointed at. The DNS answer is checked separately
 * (assertPublicTarget); the NetworkPolicy is the control that holds (review T1).
 */
export function checkScanTarget(raw) {
  if (typeof raw !== 'string' || raw.length > 300) return { ok: false, error: 'url is required' }
  let u
  try {
    u = new URL(raw)
  } catch {
    return { ok: false, error: 'url is not parseable' }
  }
  if (u.protocol !== 'https:') return { ok: false, error: 'only https is scanned' }
  if (u.username || u.password) return { ok: false, error: 'url must not carry credentials' }
  if (u.port) return { ok: false, error: 'url must not name a port' }
  if (u.pathname !== '/' || u.search || u.hash) return { ok: false, error: 'only the homepage is scanned' }
  const host = u.hostname
  if (!host.includes('.') || IPV4_LITERAL.test(host) || host.startsWith('[')) {
    return { ok: false, error: 'url must name a public hostname' }
  }
  return { ok: true, url: u.href }
}

// --- what is kept ----------------------------------------------------------------

export const SCAN_LIMITS = {
  budgetMs: 30_000, // the whole scan, Chrome's start to its kill
  loadEventMs: 20_000, // the load event; a page that never fires one is read as it stands
  quietMs: 1_000, // then one second without a request...
  quietMaxMs: 8_000, // ...waited for at most this long
  requests: 300,
  cookies: 150,
  text: 200,
  path: 120,
}

// Refused, never fetched: they cost bandwidth and say nothing about cookies or trackers. Images
// are kept, because a tracking pixel is an image.
const FAILED_TYPES = new Set(['Media', 'Font'])

export function shouldFail(resourceType) {
  return FAILED_TYPES.has(resourceType)
}

const cut = (s, n = SCAN_LIMITS.text) => String(s ?? '').slice(0, n)

/**
 * One request as evidence: its host, its path without the query, its type. Query strings carry
 * identifiers and tokens, so they are dropped here. A request that is not http(s) (data:, blob:)
 * is not network traffic and is skipped. Repeats of one host and path are kept once.
 */
export function addRequest(evidence, url, resourceType) {
  let u
  try {
    u = new URL(url)
  } catch {
    return
  }
  if (u.protocol !== 'https:' && u.protocol !== 'http:') return
  const host = cut(u.hostname.toLowerCase())
  const path = cut(u.pathname, SCAN_LIMITS.path)
  const key = `${host} ${path}`
  if (evidence.seen.has(key)) return
  if (evidence.requests.length >= SCAN_LIMITS.requests) {
    evidence.requestsDropped++
    return
  }
  evidence.seen.add(key)
  evidence.requests.push({ host, path, type: cut(resourceType || 'Other', 40), scheme: u.protocol.slice(0, -1) })
}

/** The cookies as evidence: everything about each one except its value. */
export function cookieEvidence(cookies) {
  const list = Array.isArray(cookies) ? cookies : []
  return {
    cookies: list.slice(0, SCAN_LIMITS.cookies).map((c) => ({
      name: cut(c.name),
      domain: cut(c.domain),
      path: cut(c.path, SCAN_LIMITS.path),
      // CDP: -1 (or session: true) for a session cookie, else seconds since the epoch.
      expires: c.session || !(Number(c.expires) > 0) ? -1 : Math.floor(Number(c.expires)),
      secure: c.secure === true,
      httpOnly: c.httpOnly === true,
      sameSite: cut(c.sameSite || '', 10),
    })),
    cookiesDropped: Math.max(0, list.length - SCAN_LIMITS.cookies),
  }
}

// Read once after the page has gone quiet: whether a few well-known globals exist. Booleans only,
// never their contents. pulse-backend decides what each means (internal/sitescan).
export const SCAN_GLOBALS = [
  'dataLayer', 'gtag', 'ga', 'google_tag_manager', '_paq', 'Matomo', 'plausible', 'fathom', 'sa_event', 'umami',
  'pirsch', 'goatcounter', 'rybbit', 'swetrix', 'posthog', 'mixpanel', 'amplitude', 'heap', 'hj', 'clarity',
  '_satellite', 's_gi', 'ym', 'fbq', 'ttq', 'lintrk', 'twq', 'pintrk', 'snaptr', '_hsq', 'pulse', 'pulseConfig',
]

// pulse-backend sends the globals to check with each scan (its signature list is the one list); these are
// the default when a call names none. A name is a plain JavaScript identifier, nothing else: it is
// written into the expression below with JSON.stringify, as data, so no name can carry code.
export const GLOBAL_NAME = /^[A-Za-z_$][A-Za-z0-9_$]{0,63}$/
export const MAX_GLOBALS = 128

/** The globals a scan reads: the caller's list when every name is an identifier, else null (refused). */
export function checkGlobals(list) {
  if (list === undefined || list === null) return SCAN_GLOBALS
  if (!Array.isArray(list) || list.length > MAX_GLOBALS) return null
  if (!list.every((n) => typeof n === 'string' && GLOBAL_NAME.test(n))) return null
  return [...new Set(list)]
}

export function scanReadPage(names) {
  return `(() => {
  const names = ${JSON.stringify(names)};
  const globals = {};
  for (const n of names) {
    try { globals[n] = typeof window[n] !== 'undefined'; } catch (e) { globals[n] = false; }
  }
  return { finalUrl: location.origin + location.pathname, globals };
})()`
}

export const SCAN_READ_PAGE = scanReadPage(SCAN_GLOBALS)

/** A fresh evidence record. `seen` is working state and is removed before the answer leaves. */
export function newEvidence() {
  return {
    page: { status: 0, ms: null, error: null, finalUrl: null },
    requests: [],
    requestsDropped: 0,
    cookies: [],
    cookiesDropped: 0,
    globals: {},
    userAgent: null,
    seen: new Set(),
  }
}

/** The evidence as it leaves the runner: working state removed, the final address cut. */
export function finishEvidence(evidence) {
  const { seen, ...out } = evidence
  if (out.page.finalUrl) {
    try {
      const u = new URL(out.page.finalUrl)
      out.page.finalUrl = cut(`${u.protocol}//${u.hostname}${u.pathname}`, SCAN_LIMITS.text)
    } catch {
      out.page.finalUrl = null
    }
  }
  return out
}
