// ---------------------------------------------------------------------------
// The /pdf mode's rules (PULSE-133): WHAT the runner may print, and HOW.
//
// /run and /capture render customer domains. /pdf renders exactly one thing: a Pulse report's
// own print page, https://pulse.ciphera.net/r/<token>/print. Anything else is refused BEFORE a
// browser starts — the caller holds the runner token, but a print of an arbitrary URL is a
// rendering oracle this mode has no reason to offer. The allowlist is an origin set plus a path
// shape, so a staging runner can be given its own app origin (PDF_ALLOWED_ORIGINS) without the
// path rule loosening.
//
// Kept in its own module so the rules are TESTS, not comments (pdf-target.test.mjs).
// ---------------------------------------------------------------------------

export const DEFAULT_PDF_ORIGINS = ['https://pulse.ciphera.net']

// The report print route: /r/<43-char base64url token>/print.
const PRINT_PATH = /^\/r\/[A-Za-z0-9_-]{43}\/print$/

/**
 * The origins /pdf may print, from PDF_ALLOWED_ORIGINS (comma-separated), else the default.
 * @param {Record<string, string|undefined>} env
 * @returns {string[]}
 */
export function parseAllowedOrigins(env) {
  const raw = (env.PDF_ALLOWED_ORIGINS || '').trim()
  if (!raw) return DEFAULT_PDF_ORIGINS
  const out = []
  for (const part of raw.split(',')) {
    const v = part.trim()
    if (!v) continue
    try {
      out.push(new URL(v).origin)
    } catch {
      // An unparseable entry allows nothing, rather than something unintended.
    }
  }
  return out
}

/**
 * Checks a /pdf target against the allowlist.
 * @param {string} raw
 * @param {string[]} allowedOrigins
 * @returns {{ok: true, url: URL} | {ok: false, error: string}}
 */
export function checkPdfTarget(raw, allowedOrigins) {
  if (typeof raw !== 'string' || raw === '') return { ok: false, error: 'url is required' }
  let u
  try {
    u = new URL(raw)
  } catch {
    return { ok: false, error: 'url is not parseable' }
  }
  if (u.username || u.password) return { ok: false, error: 'url must not carry credentials' }
  if (!allowedOrigins.includes(u.origin)) return { ok: false, error: 'url origin is not allowed for /pdf' }
  if (!PRINT_PATH.test(u.pathname)) return { ok: false, error: 'url is not a report print page' }
  const theme = u.searchParams.get('theme')
  if (theme !== 'light' && theme !== 'dark') return { ok: false, error: 'theme must be light or dark' }
  return { ok: true, url: u }
}

// Page.printToPDF's parameters: 16:9 landscape pages (13.333in x 7.5in, the size of a
// widescreen slide), no margins, backgrounds printed, and the page's own @page size preferred —
// so the PDF's pages are the slides themselves and drop into Keynote or Google Slides.
export const PDF_PRINT_OPTIONS = Object.freeze({
  printBackground: true,
  paperWidth: 13.333,
  paperHeight: 7.5,
  marginTop: 0,
  marginBottom: 0,
  marginLeft: 0,
  marginRight: 0,
  preferCSSPageSize: true,
})

// How long the print waits for the page to say it is ready (<html data-print-ready="true">)
// after load. The report page renders from one fetch; past this the page is printed as it
// stands and the log says it never signalled.
export const PRINT_READY_TIMEOUT_MS = 10_000
