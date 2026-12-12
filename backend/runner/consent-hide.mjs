// The consent step of the site picture and the daily capture (10-12-2026): before the picture runner draws a home
// page (runPicture in job-child.mjs), and before the capture draws a site's whole page (runCdpCapture: the picture
// taken after a site is added, the daily refresh and the scroll-depth card's picture), the dialogs of well-known
// cookie-consent platforms are kept from being drawn, so the picture shows the site and not a banner over it. The
// capture also releases the scroll lock some of these platforms put on the page while their dialog is open
// (CONSENT_SCROLL_LOCKS), so that it draws the whole page and not one screen. The scan, the install check, the PDF and
// every Lighthouse job draw pages as they always have.
//
// 🔴 HIDE, NEVER CLICK. Nothing is pressed. An Accept or Reject press consents on nobody's behalf, loads the trackers
// it unlocks and changes the site's state; the dialog here stays in the page, untouched, and a style only stops it
// being drawn.
// 🔴 NO TEXT HEURISTICS. An element is hidden because a known platform's own markup names it (an id, a class or a tag
// that platform writes), never because it says "cookie": that would hide a bakery's menu, or a site's notice about
// its own product. A dialog a site built itself therefore stays in the picture.
//
// How: a script added through CDP at the start of every new document (Page.addScriptToEvaluateOnNewDocument), in a
// world of its own, so the page's scripts can neither see nor change its code. It adopts one constructed stylesheet:
// `display: none !important` for every selector below, inside a cascade layer, because an !important declaration in a
// layer wins over every !important declaration outside one, so a platform's own `display: block !important` cannot
// bring its dialog back. A page that removes the sheet (it replaces document.adoptedStyleSheets) gets it back at the
// next change to its DOM, at its two load events, and in the check right before the picture
// (CONSENT_CHECK). The main frame only: a frame inside the page is never touched.
// ⚠️ Chrome runs the script when the document first needs a script context, which is before the page's own first
// script: so on a page that runs no script at all it never runs, and the check right before the picture installs the
// sheet instead (consent.e2e.mjs, /csp/ and /control/). A consent platform is a script, so its page always has one.
// The capture's own first read of the page, before its pre-scroll, needs that context too, so in the capture the script
// has always run before the pre-scroll (early: true in every capture case of consent.e2e.mjs).
//
// Each platform's selectors come from that platform's own markup: its script or its plugin's templates, and, where a
// Swiss visitor is shown the dialog (the picture runner draws from Switzerland), a live site where it was seen hidden.
// The records: an internal note (the picture) and
// an internal note (the capture).

/**
 * The platforms, each named beside the selectors that hide its dialog (and its dimming backdrop, where that is an
 * element of its own). A selector is a plain id, class, tag or id-prefix attribute, never a text match, and every one
 * carries the platform's own name in it, so a site's own content cannot match by accident.
 */
export const CONSENT_PLATFORMS = Object.freeze([
  // The root the SDK appends to body: banner, preference centre, their dark filter, the floating button. The parts by
  // name too, for a site that places them itself.
  { name: 'OneTrust', selectors: ['#onetrust-consent-sdk', '#onetrust-banner-sdk', '#onetrust-pc-sdk', '.onetrust-pc-dark-filter'] },
  // The dialog, and the underlay its pop-up layout dims the page with.
  { name: 'Cookiebot', selectors: ['#CybotCookiebotDialog', '#CybotCookiebotDialogBodyUnderlay'] },
  // The host of the notice, the pop-up and its backdrop.
  { name: 'Didomi', selectors: ['#didomi-host'] },
  // The current interface (an aside with a shadow root) and the previous one.
  { name: 'Usercentrics', selectors: ['#usercentrics-cmp-ui', '#usercentrics-root'] },
  // The container of the dialog and of its backdrop.
  { name: 'Quantcast Choice', selectors: ['#qc-cmp2-container'] },
  // The banner's container and the banner; the pop-up consent manager and its backdrop.
  { name: 'TrustArc', selectors: ['#consent_blackbar', '#truste-consent-track', '.truste_box_overlay', '.truste_overlay'] },
  // The container of the message's frame (its id ends in the message's number).
  { name: 'Sourcepoint', selectors: ['div[id^="sp_message_container_"]'] },
  // The shadow-root version's host, the dialog, and the layer that dims the page.
  { name: 'consentmanager', selectors: ['#cmpwrapper', '#cmpbox', '#cmpbox2'] },
  // The container (it is also the soft cookie wall) and the banners in it.
  { name: 'Complianz', selectors: ['#cmplz-cookiebanner-container', '.cmplz-cookiebanner'] },
  // The banner, its overlay and the preference modal; the WordPress plugin's older layout.
  { name: 'CookieYes', selectors: ['.cky-consent-container', '.cky-overlay', '.cky-modal', '#cookie-law-info-bar', '.cli-modal-backdrop'] },
  // The classic banner (its dimming is its own ::before) and the newer banner element.
  { name: 'iubenda', selectors: ['#iubenda-cs-banner', 'tb-banner-wrapper'] },
  // The dialog and the floating button shown beside it.
  { name: 'Borlabs Cookie', selectors: ['#BorlabsCookieBox', '#BorlabsCookieWidget'] },
  { name: 'Axeptio', selectors: ['#axeptio_overlay'] },
  // The window that holds the dialog, the drawer and the widget.
  { name: 'Osano', selectors: ['.osano-cm-window'] },
  { name: 'Termly', selectors: ['#termly-code-snippet-support'] },
  // The default container, and the notice and modal wherever a site mounts them.
  { name: 'Klaro', selectors: ['#klaro', '.klaro .cookie-notice', '.klaro .cookie-modal'] },
  // The dialog element (a <dialog>).
  { name: 'CookieFirst', selectors: ['.cookiefirst-root'] },
  // The current banner's container, and the older injected banner and its wrapper.
  { name: 'Cookie Script', selectors: ['.cookiescript_banner_container', '#cookiescript_injected_wrapper', '#cookiescript_injected'] },
  { name: 'HubSpot', selectors: ['#hs-eu-cookie-confirmation'] },
  // Shopify's own banner, and its preferences with their overlay.
  { name: 'Shopify', selectors: ['#shopify-pc__banner', '#shopify-pc__prefs', '.shopify-pc__prefs__overlay'] },
  { name: 'Transcend', selectors: ['#transcend-consent-manager'] },
  { name: 'Fast CMP', selectors: ['#fast-cmp-root'] },
  // The WordPress plugins (by active installs): Cookie Notice's own banner and its hosted Cookie Compliance banner.
  { name: 'Cookie Notice', selectors: ['#cookie-notice[class*="cn-position-"]', '#hu.hu-wrapper'] },
  { name: 'GDPR Cookie Compliance', selectors: ['#moove_gdpr_cookie_info_bar', '#moove_gdpr_cookie_modal'] },
  { name: 'CookieAdmin', selectors: ['.cookieadmin_law_container', '.cookieadmin_cookie_modal', '.cookieadmin_modal_overlay'] },
  { name: 'WPConsent', selectors: ['#wpconsent-root'] },
  { name: 'SureCookie', selectors: ['#surecookie-public-root'] },
  // The open-source Cookie Consent banner (Beautiful Cookie Consent Banner and many hand-made installs).
  { name: 'Cookie Consent (Osano, open source)', selectors: ['.cc-window'] },
].map((p) => Object.freeze({ name: p.name, selectors: Object.freeze([...p.selectors]) })))

/**
 * The scroll locks that stop the daily capture from drawing the whole page, each read from the platform's own rules on
 * live pages, and what the capture sets instead: the properties the lock sets, back to their initial values. The
 * capture only (consentCaptureCss); the picture draws the first screen, which a lock does not change.
 *
 * A lock is released only while its platform's dialog is in the page (lockGate: the lock's mark on html, and one of
 * the platform's own selectors from CONSENT_PLATFORMS inside it), so a page with no known platform, or one that only
 * uses a platform's class name, keeps every rule of its own.
 *
 * Only a lock that takes the page out of the document's height is here. `position: fixed` on body leaves the document
 * one screen tall, and the capture draws the document. A lock made of overflow alone stops a person's scrolling but
 * not the capture's, which scrolls the page itself and measures its whole height: measured with each platform's own
 * rule (Cookie Script's class, consentmanager's and Shopify's inline overflow on body, iubenda's on html and body,
 * OneTrust's while its preference centre is open), every one leaves the capture as tall as the page. The record:
 * an internal note, "Scroll locks".
 */
export const CONSENT_SCROLL_LOCKS = Object.freeze([
  // `.sp-message-open { height: 100vh !important }` and `.sp-message-open body { overflow: hidden !important;
  // position: fixed !important; top: 0 !important }`: Sourcepoint's own rules, the same on three unrelated sites, with
  // its class on html while its message is open.
  { name: 'Sourcepoint', root: 'html.sp-message-open', html: { height: 'auto' }, body: { position: 'static', overflow: 'visible', top: 'auto' } },
  // `html[data-fast-cmp-locked] body { position: fixed !important }`: Fast CMP's own rule, with its attribute on html.
  { name: 'Fast CMP', root: 'html[data-fast-cmp-locked]', body: { position: 'static' } },
].map((l) => Object.freeze({
  name: l.name, root: l.root,
  ...(l.html ? { html: Object.freeze({ ...l.html }) } : {}),
  ...(l.body ? { body: Object.freeze({ ...l.body }) } : {}),
})))

// The isolated world's name and the style's cascade layer. The page cannot read either.
export const CONSENT_WORLD = 'pulse-picture-consent'
// How long the check before the picture may take. It reads a few selectors; a page whose main thread is stuck past
// this is drawn without the answer (the style is in place either way).
export const CONSENT_CHECK_MS = 2_000
const LAYER = 'pulse-picture-consent'
// The world's own global that puts the sheet back (the page's scripts live in another world and never see it).
const KEEP = '__pulsePictureConsentKeep'

/**
 * The style: one rule per selector, so a selector a Chrome cannot parse loses only its own rule. With `locks` (the
 * capture's), the rules that release each lock follow, in the same layer: an !important declaration there wins over
 * the platform's own !important lock outside any layer.
 */
export function consentHideCss(platforms = CONSENT_PLATFORMS, locks = []) {
  const rules = []
  for (const p of platforms) for (const s of p.selectors) rules.push(`  ${s} { display: none !important; }`)
  for (const lock of locks) {
    const gate = lockGate(lock, platforms)
    if (lock.html) rules.push(`  ${gate} { ${declarations(lock.html)} }`)
    if (lock.body) rules.push(`  ${gate} body { ${declarations(lock.body)} }`)
  }
  return `@layer ${LAYER} {\n${rules.join('\n')}\n}`
}

// Installs the sheet in this document and keeps it there. Runs at the document's start in CONSENT_WORLD; the check
// runs it again when it finds nothing installed.
function installSource(css) {
  return `(() => {
  if (window.top !== window) return;
  if (typeof window.${KEEP} === 'function') return;
  let sheet = null;
  const keep = () => {
    try {
      if (!sheet) {
        sheet = new CSSStyleSheet();
        sheet.replaceSync(${JSON.stringify(css)});
      }
      const list = document.adoptedStyleSheets;
      if (!list.includes(sheet)) document.adoptedStyleSheets = [...list, sheet];
      return true;
    } catch (err) {
      return false;
    }
  };
  window.${KEEP} = keep;
  keep();
  new MutationObserver(() => { keep(); }).observe(document, { childList: true, subtree: true });
  document.addEventListener('DOMContentLoaded', () => { keep(); });
  window.addEventListener('load', () => { keep(); });
})();`
}

/** The selector that holds while a lock's platform has its mark on html and one of its own dialog elements in the page. */
export function lockGate(lock, platforms = CONSENT_PLATFORMS) {
  const platform = platforms.find((p) => p.name === lock.name)
  return `${lock.root}:has(${platform.selectors.join(', ')})`
}

const declarations = (props) => Object.entries(props).map(([k, v]) => `${k}: ${v} !important;`).join(' ')

/** The capture's style: the picture's hiding rules, then the release of each platform's scroll lock. */
export function consentCaptureCss() {
  return consentHideCss(CONSENT_PLATFORMS, CONSENT_SCROLL_LOCKS)
}

/** The script added to every new document of the picture's page, in CONSENT_WORLD. */
export const CONSENT_HIDE_SCRIPT = installSource(consentHideCss())
/** The capture's: the same script with the capture's style (the hiding rules and the lock releases). */
export const CAPTURE_CONSENT_SCRIPT = installSource(consentCaptureCss())

/**
 * Evaluated in CONSENT_WORLD right before the page is drawn: puts the sheet back if the page removed it (and
 * installs it if the early script never ran), then reads which platforms' elements are in the page and how many of
 * them are still drawn (neither they nor an ancestor is display: none: an element the style cannot reach, such as one
 * with the platform's own inline !important, is hidden all the same when its root is). `early` says the sheet was there
 * from the document's start.
 */
function checkSource(css, locks = []) {
  // With locks (the capture's): the locks whose gate holds, which the style has released.
  const released = locks.length
    ? `  const released = [];
  for (const [name, gate] of ${JSON.stringify(locks.map((l) => [l.name, lockGate(l)]))}) {
    try { if (document.documentElement.matches(gate)) released.push(name); } catch (err) { }
  }
`
    : ''
  return `(() => {
  const early = typeof window.${KEEP} === 'function';
  ${installSource(css)}
  const kept = typeof window.${KEEP} === 'function' && window.${KEEP}() === true;
  const drawn = (el) => {
    for (let e = el; e; e = e.parentElement) if (getComputedStyle(e).display === 'none') return false;
    return true;
  };
  const hidden = [];
  let shown = 0;
  for (const [name, selectors] of ${JSON.stringify(CONSENT_PLATFORMS.map((p) => [p.name, p.selectors]))}) {
    let found = false;
    for (const s of selectors) {
      let els = [];
      try { els = document.querySelectorAll(s); } catch (err) { continue; }
      for (const el of els) {
        found = true;
        if (drawn(el)) shown++;
      }
    }
    if (found) hidden.push(name);
  }
${released}  return { hidden, shown, early, kept${locks.length ? ', released' : ''} };
})()`
}
export const CONSENT_CHECK = checkSource(consentHideCss())
/** The capture's check: the same, with the capture's style, and the names of the scroll locks it released. */
export const CAPTURE_CONSENT_CHECK = checkSource(consentCaptureCss(), CONSENT_SCROLL_LOCKS)

const KNOWN = new Set(CONSENT_PLATFORMS.map((p) => p.name))
const KNOWN_LOCKS = new Set(CONSENT_SCROLL_LOCKS.map((l) => l.name))

/**
 * What the job keeps of the check: platform names from the list only, and counts. The check runs inside the page's
 * renderer, so nothing it returns is trusted to be well-formed; a word that is not a platform's name never reaches a
 * log line. null when there is no usable answer.
 */
export function readConsentCheck(value) {
  if (!value || typeof value !== 'object' || !Array.isArray(value.hidden)) return null
  const hidden = [...new Set(value.hidden.filter((n) => typeof n === 'string' && KNOWN.has(n)))]
  const shown = Number.isInteger(value.shown) && value.shown >= 0 ? Math.min(value.shown, 1000) : null
  // The capture's check also names the scroll locks it released; the picture's never does.
  const released = Array.isArray(value.released)
    ? [...new Set(value.released.filter((n) => typeof n === 'string' && KNOWN_LOCKS.has(n)))]
    : []
  return { hidden, shown, early: value.early === true, kept: value.kept === true, released }
}
