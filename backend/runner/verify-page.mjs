// The install check's pure parts (16-11-2026): what the verify job injects into the page, what it
// reads back, and how it recognises the tracker's requests. The CDP flow is runVerify in
// job-child.mjs. Plan: an internal note
//
// The runner MEASURES and pulse-backend DECIDES: everything here is evidence, never a verdict.

// Runs before any of the site's own scripts (Page.addScriptToEvaluateOnNewDocument).
// - navigator.webdriver: the tracker returns at once when it is true (it skips automation by
//   design), and a browser driven over CDP may report it. The check must see what a visitor's
//   browser does.
// - securitypolicyviolation: the page's own record of what its Content Security Policy refused, the
//   one source that names the policy as the cause.
export const VERIFY_INIT_SCRIPT = `(() => {
  try { Object.defineProperty(Navigator.prototype, 'webdriver', { get: () => false, configurable: true }) } catch (e) {}
  window.__pulseVerifyViolations = [];
  document.addEventListener('securitypolicyviolation', (e) => {
    try {
      window.__pulseVerifyViolations.push({
        blockedURI: String(e.blockedURI || '').slice(0, 300),
        directive: String(e.effectiveDirective || e.violatedDirective || '').slice(0, 100),
      });
    } catch (err) {}
  }, true);
})()`

// Read after the wait: the tags that load Pulse (each with the address and the site key it names), a global config
// (GTM installs), and the violations.
export const VERIFY_READ_PAGE = `(() => {
  const tags = [...document.querySelectorAll('script')]
    .filter((s) => /ciphera\\.net\\/(v[\\d.]+\\/)?script\\.js(\\?|$)/.test(s.src || '') || s.hasAttribute('data-domain') || s.hasAttribute('data-site-key'))
    .slice(0, 5)
    .map((s) => ({
      src: String(s.src || '').slice(0, 300),
      domain: s.getAttribute('data-domain'),
      siteKey: s.hasAttribute('data-site-key') ? String(s.getAttribute('data-site-key')).slice(0, 64) : null,
    }));
  return {
    finalUrl: location.href.slice(0, 300),
    tags,
    pulseConfig: typeof window.pulseConfig === 'object' && window.pulseConfig !== null,
    violations: (window.__pulseVerifyViolations || []).slice(0, 10),
  };
})()`

// The tracker's sends: a pageview or custom event, and the engagement beacon. Both are answered by
// the test browser itself (Fetch.fulfillRequest), so nothing reaches ingest and nothing is counted.
export const INTERCEPT_PATTERNS = [
  { urlPattern: '*/api/v1/events*', requestStage: 'Request' },
  { urlPattern: '*/api/v1/engagement*', requestStage: 'Request' },
]

/** True for a request that loads the Pulse script itself (not the interactions add-on). */
export function isPulseScriptUrl(url, tagSrcs = []) {
  if (typeof url !== 'string') return false
  const clean = url.split('#')[0]
  if (tagSrcs.some((s) => s && clean === s.split('#')[0])) return true
  return /^https:\/\/js\.ciphera\.net\/(v[\d.]+\/)?script\.js(\?|$)/.test(clean)
}

/**
 * What one intercepted send says: its kind, the domain it reports and the site key it carries (`site`, tracker 1.12.0).
 * A body that is not JSON is kept as such, never guessed at.
 */
export function readSend(url, method, postData) {
  const kind = /\/api\/v1\/engagement/.test(url) ? 'engagement' : 'event'
  if (method !== 'POST') return { kind, method, preflight: method === 'OPTIONS' }
  let body = null
  try {
    body = JSON.parse(postData || '')
  } catch {
    return { kind, method, parsed: false }
  }
  return {
    kind,
    method,
    parsed: true,
    domain: typeof body?.domain === 'string' ? body.domain.slice(0, 253) : null,
    siteKey: typeof body?.site === 'string' ? body.site.slice(0, 64) : null,
    // A pageview carries no event name; a custom event does.
    pageview: kind === 'event' && !body?.name,
  }
}

/** The answer the test browser gives the tracker: accepted, no id (so no engagement clock starts). */
export function fulfilment(method) {
  const headers = [
    { name: 'Access-Control-Allow-Origin', value: '*' },
    { name: 'Access-Control-Allow-Methods', value: 'POST, OPTIONS' },
    { name: 'Access-Control-Allow-Headers', value: 'Content-Type' },
    { name: 'Content-Type', value: 'application/json' },
  ]
  if (method === 'OPTIONS') return { responseCode: 204, responseHeaders: headers, body: '' }
  return { responseCode: 202, responseHeaders: headers, body: Buffer.from('{}').toString('base64') }
}

/**
 * How one /verify request is run and logged. A check marked background (`"background": true`, pulse-backend's look
 * before an install reminder, 08-12-2026) is a job nobody waits on: it waits behind every job already waiting instead
 * of taking the priority lane, and its log lines say it is one. A person's "Check now" keeps the priority lane. No
 * check's log lines name its address (10-12-2026: until then a person's check logged it).
 * @param {unknown} body the request's parsed JSON body
 * @returns {{ background: boolean, priority: boolean, logFields: (fields?: object) => object }}
 */
export function verifyRequest(body) {
  const background = body !== null && typeof body === 'object' && body.background === true
  return {
    background,
    priority: !background,
    logFields: (fields = {}) => (background ? { background: true, ...fields } : { ...fields }),
  }
}

/**
 * The evidence of a homepage whose name did not resolve (10-12-2026). The runner's address check refuses such a name
 * before any browser opens it, and a refusal used to end the check as "failed" in pulse-backend; it is an answer the
 * check reports instead: the browser's own word for it, so pulse-backend's installcheck reads the page step as
 * unreachable ("Your homepage didn't answer") exactly as when the browser met it, and tries the address's twin. The
 * same shape as internal/installcheck/testdata/unreachable.json.
 */
export function unresolvedEvidence() {
  return { page: { status: 0, ms: null, error: 'net::ERR_NAME_NOT_RESOLVED' }, scripts: [], sends: [], read: null }
}

/**
 * What /verify answers for a target the address check refused (kind: refusalKind of the refusal, message: its text): a
 * name that did not resolve is the check's answer, 200 with unresolvedEvidence; any other refusal (not a public
 * address, not an http(s) URL) stays a 400 with the refusal's message.
 */
export function verifyRefusalAnswer(kind, message) {
  if (kind === 'dns') return { status: 200, body: { evidence: unresolvedEvidence() } }
  return { status: 400, body: { error: message } }
}
