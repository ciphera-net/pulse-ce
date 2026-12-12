// The site picture's pure parts (05-12-2026): what the picture runner accepts, how its Chrome is started, and
// what it draws. The CDP flow is runPicture in job-child.mjs.
// Design: an internal note (3.1, 4).
//
// One picture: the first screen of a home page somebody looked up before it is a site in Pulse (the add-site
// screen, the sign-up page). The runner DRAWS and pulse-backend DECIDES: the main document's status travels
// with the picture, and pulse-backend refuses anything but a 2xx (a bot wall or an error page is never shown
// as somebody's site).
//
// 🔴 The address is never logged, here or in server.mjs: it is the choice of somebody who is about to sign up
// (the look-up's rule, internal/api/site_lookup.go).

import { checkScanTarget, namedUserAgent } from './scan-page.mjs'
import { isBlockedAddress } from './public-address.mjs'
import { egressProxyOn } from './egress-proxy.mjs'

// The window drawn: 1280 by 800 at scale 1, the first screen and nothing below it. Measured on twelve public
// sites at quality 70: 37 KB at the median, 57 KB at most (the design, 2.1).
export const PICTURE_VIEWPORT = { width: 1280, height: 800, deviceScaleFactor: 1, mobile: false }
export const PICTURE_WEBP_QUALITY = 70

export const PICTURE_LIMITS = {
  budgetMs: 25_000, // the whole picture, Chrome's start to its kill
  loadEventMs: 15_000, // the load event; a page that never fires one is drawn as it stands
  settleMs: 1_000, // then this long for late paint (a web font, a hero image)
}

// After this many pictures the process drains and exits, and Kubernetes starts a fresh container (the scan's
// review C7): a page that ever got code running in this process keeps it for at most this long.
export const PICTURES_BEFORE_EXIT = 100

// The scan's hardening for pages nobody vetted (scan-page.mjs, review C5): no JIT and no WebAssembly, a capped
// JavaScript heap, no WebGL. Both V8 flags sit in ONE --js-flags (Chrome keeps only the last of a repeated
// switch). The scan's --disable-site-isolation-trials is left out on purpose: the scan turns isolation off to
// see an iframe's requests, and a picture reads no requests, so it keeps every frame in its own process.
// 🔴 Never --remote-allow-origins (review C2): it lets a page open Chrome's DevTools socket on 127.0.0.1.
export const PICTURE_CHROME_FLAGS = [
  '--js-flags=--jitless --max-old-space-size=512',
  '--disable-webgl',
  '--disable-3d-apis',
]

// Named at the end of Chrome's own user agent, so a site owner can see who loaded the page and block the
// picture alone (the scan's ruling D-S5, 18-11-2026).
export const PICTURE_TOKEN = 'PulseSitePicture/1.0 (+https://pulse.ciphera.net)'

/** The user agent a picture sends: Chrome's own, read as the Chrome it is, with the picture named at the end. */
export function pictureUserAgent(browserUserAgent) {
  return namedUserAgent(browserUserAgent, PICTURE_TOKEN)
}

/**
 * The picture runner draws one kind of address only, the scan's: https, a hostname, the path "/".
 * pulse-backend builds it from the host its look reached; this refuses anything else, so a bug or a forged
 * call there cannot widen what the browser is pointed at. The DNS answer is checked separately
 * (assertPublicTarget); the NetworkPolicy is the control that holds.
 */
export function checkPictureTarget(raw) {
  return checkScanTarget(raw)
}

/**
 * Whether the page a picture shows may leave the runner. The address was checked before Chrome went to it, but a
 * redirect or a script can end the visit anywhere, the runner's own server on loopback included, which no
 * NetworkPolicy sees (an internal note, notes). So the page as drawn must be an
 * http(s) page on a name (not an address, not localhost or a name under it), the address Chrome took that very
 * document from must be public (what Chrome connected to, so no DNS answer can hide a local one), and the page must
 * not have changed while it was drawn.
 *
 * `final` is what the job reports: { url, remoteIP, moved }. Answers null when the picture may leave, else a fixed
 * reason that names no address (it is logged).
 */
export function finalPageProblem(final) {
  if (!final || typeof final.url !== 'string') return 'no final page'
  if (final.moved !== false) return 'moved while drawn'
  let u
  try {
    u = new URL(final.url)
  } catch {
    return 'not a web page'
  }
  if (u.protocol !== 'https:' && u.protocol !== 'http:') return 'not a web page'
  const host = u.hostname.toLowerCase().replace(/\.$/, '')
  if (!host || host === 'localhost' || host.endsWith('.localhost')) return 'a local name'
  // The URL parser writes every IPv4 form (0x7f.1, 2130706433) as four decimals, and IPv6 in brackets.
  if (host.startsWith('[') || /^\d{1,3}(\.\d{1,3}){3}$/.test(host)) return 'an address, not a name'
  const ip = typeof final.remoteIP === 'string' ? final.remoteIP.replace(/^\[(.*)\]$/, '$1') : ''
  if (!ip) return 'no address'
  if (isBlockedAddress(ip, ip.includes(':') ? 6 : 4)) return 'not a public address'
  return null
}

/**
 * The same decision with the Community Edition's egress proxy on (egress-proxy.mjs, review F2). Every document then
 * reaches Chrome from this job's own proxy on 127.0.0.1, so Chrome's remote address no longer says where a page came
 * from, and the proxy is the witness instead. The page may leave only when Chrome took it from exactly this job's proxy
 * (127.0.0.1 and its port), and every address the proxy connected to for the page's host is public: the addresses it
 * checked and filed at connect time, never a fresh lookup. A page with no such record, or from any other endpoint, is
 * refused. Every other rule is finalPageProblem's, judged on the address the proxy connected to.
 *
 * `final` is what the job reports with the proxy on: { url, remoteIP, remotePort, moved, proxy: { port, addresses } }.
 * Answers null when the picture may leave, else a fixed reason that names no address (it is logged).
 */
export function proxiedFinalPageProblem(final) {
  if (!final || typeof final.url !== 'string') return 'no final page'
  const proxy = final.proxy
  const port = proxy && proxy.port
  if (!Number.isInteger(port) || port <= 0 || final.remoteIP !== '127.0.0.1' || final.remotePort !== port) {
    return 'not through the proxy'
  }
  const addresses = Array.isArray(proxy.addresses) ? proxy.addresses : []
  if (addresses.length === 0) return 'no proxy record'
  for (const a of addresses) {
    if (typeof a !== 'string' || !a || isBlockedAddress(a, a.includes(':') ? 6 : 4)) return 'not a public address'
  }
  return finalPageProblem({ url: final.url, remoteIP: addresses[0], moved: final.moved })
}

/**
 * The final-page rule this runner applies: finalPageProblem without the egress proxy (Cloud, whose NetworkPolicy
 * holds), proxiedFinalPageProblem with it. The setting is the one the jobs read, RUNNER_EGRESS_PROXY.
 */
export function finalPageRule(env = process.env) {
  return egressProxyOn(env) ? proxiedFinalPageProblem : finalPageProblem
}
