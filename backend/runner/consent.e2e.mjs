// Local harness for the consent step (consent-hide.mjs) of the picture (runPicture in job-child.mjs) and of the daily
// capture (runCdpCapture). NOT a
// *.test.mjs on purpose: `node --test` runs on node:22-alpine in CI, which has no browser, and a skipped suite reports
// as a pass (the capture hazards' rule, capture-hazards.e2e.mjs).
//
//   CHROME_PATH=/path/to/chrome-headless-shell node consent.e2e.mjs
//
// It serves fixture pages on 127.0.0.1, draws each with the picture job exactly as server.mjs runs it (a child
// process, runInChild), and reads the drawn WebP's pixels in a second Chrome. Each fixture uses solid colours, so a
// banner, a backdrop or the site's own header is either in the picture or not:
//   /platforms/       three platforms' markup (OneTrust, Cookiebot, Didomi) with their own !important rules, an inline
//                     !important on OneTrust's banner, Cookiebot added after the load event: all hidden, while the
//                     site's own fixed header stays;
//   /drops-the-style/ a page that removes the adopted style after its load and changes nothing after: put back by the
//                     check before the picture;
//   /csp/             a strict Content-Security-Policy (no inline style or script): the style still applies;
//   /control/         the site's own fixed header and its own cookie bar, no platform: both stay, nothing is named.
// Then the capture job draws the same four and /scroll/ the way it does every day (desktop, the whole page, after its
// pre-scroll), and the decoder counts each colour over the whole picture, since a capture is as tall as the page:
//   /scroll/          a banner that arrives with the first scroll (Complianz), a message taken out and put back at every
//                     scroll with the page dropping every adopted sheet each time (Sourcepoint), a bar in the page below
//                     the first screen (CookieYes): all hidden, while the site's own header and footer stay. The page
//                     also marks, in its own markup, any scroll at which one of them was drawn, so a style that only
//                     arrived after the pre-scroll would show in the picture.
// And the scroll locks the capture releases (CONSENT_SCROLL_LOCKS), each page 2,960 px tall or more:
//   /sp-locked/       Sourcepoint's own lock rules and its class on html, its message over the whole window, the
//                     site's own inline style on body (as heise.de): the whole page is drawn (one window tall
//                     without the release), without the message;
//   /sp-own-overflow/ the same with the site's own `html { overflow-y: scroll }` (as theguardian.com), which stays: the
//                     page marks it in the picture if it ever changes;
//   /fast-cmp-locked/ Fast CMP's own lock rule and its attribute on html (as w3schools.com): the whole page is drawn;
//   /own-lock/        no known platform, the site's own lock on its own class: kept, one screen tall;
//   /sp-class-only/   Sourcepoint's class and lock rules with no Sourcepoint message in the page: kept, nothing released.
// Exit code is the number of failed expectations.

import http from 'node:http'
import { existsSync } from 'node:fs'
import * as chromeLauncher from 'chrome-launcher'
import { runInChild } from './child-job.mjs'
import { PICTURE_VIEWPORT } from './picture-page.mjs'

const CHROME_CANDIDATES = [
  process.env.CHROME_PATH,
  '/usr/bin/chromium',
  '/usr/bin/chromium-browser',
  '/usr/bin/google-chrome',
].filter(Boolean)
const chromePath = CHROME_CANDIDATES.find((p) => existsSync(p))
if (!chromePath) {
  console.error('no Chrome found. Set CHROME_PATH (a chrome-headless-shell). Tried:\n  ' + CHROME_CANDIDATES.join('\n  '))
  process.exit(2)
}
process.env.CHROME_PATH = chromePath

const BLUE = [29, 78, 216] // the site's own header
const WHITE = [255, 255, 255] // the page behind
const RED = [220, 38, 38] // OneTrust's banner
const GREEN = [22, 163, 74] // Cookiebot's dialog
const PURPLE = [147, 51, 234] // Didomi's notice
const ORANGE = [234, 88, 12] // consentmanager's box
const YELLOW = [234, 179, 8] // Quantcast Choice's box
const AMBER = [245, 158, 11] // the site's own cookie bar
const PINK = [219, 39, 119] // Complianz's banner
const CYAN = [6, 182, 212] // Sourcepoint's message
const TEAL = [13, 148, 136] // CookieYes's bar
const NAVY = [30, 41, 59] // the site's own footer
const BROWN = [120, 53, 15] // the page's own mark: a platform's dialog was drawn at a scroll, or html's overflow changed
const hex = ([r, g, b]) => `#${[r, g, b].map((v) => v.toString(16).padStart(2, '0')).join('')}`

const HEADER = `<header id="site-header" style="position:fixed;top:0;left:0;right:0;height:80px;background:${hex(BLUE)};z-index:10"></header>`
const BODY = '<main style="padding-top:120px;height:3000px"><h1 style="font:32px sans-serif;margin:0 0 0 40px">The site</h1></main>'
// Sourcepoint's own lock rules, as read on heise.de, theguardian.com and sourcepoint.com (with its class on html).
const SP_LOCK = '<style>.sp-message-open{height:100vh!important}.sp-message-open body{overflow:hidden!important;position:fixed!important;top:0!important}</style>'
// A page 2,960 px tall, with the site's own footer at its end (orange: no text on the page comes near it).
const TALL = `<main style="padding-top:120px;height:2600px"><h1 style="font:32px sans-serif;margin:0 0 0 40px">The site</h1></main>
    <footer id="site-footer" style="height:240px;background:${hex(ORANGE)}"></footer>`

const PAGES = {
  '/platforms/': [200, `<!doctype html><title>Platforms</title><style>
      body { margin: 0; background: #fff }
      /* The platforms' own rules: !important, and more specific than the runner's selectors. */
      html body div#onetrust-consent-sdk { display: block !important }
      .onetrust-pc-dark-filter { position: fixed; inset: 0; background: rgba(0, 0, 0, .5); z-index: 2147483645 }
      #onetrust-banner-sdk { position: fixed; left: 0; right: 0; bottom: 0; height: 160px; background: ${hex(RED)}; z-index: 2147483646 }
    </style>${HEADER}${BODY}
    <div id="onetrust-consent-sdk"><div class="onetrust-pc-dark-filter"></div>
      <div id="onetrust-banner-sdk" style="display: block !important"><button>Accept</button></div></div>
    <script>
      // Didomi mounts at DOMContentLoaded; Cookiebot arrives after the load event, as a late consent script does.
      document.addEventListener('DOMContentLoaded', () => {
        const host = document.createElement('div')
        host.id = 'didomi-host'
        host.innerHTML = '<div class="didomi-popup-backdrop" style="position:fixed;inset:0;background:rgba(255,255,255,.8);z-index:2147483600"></div>'
          + '<div id="didomi-notice" style="position:fixed;top:120px;right:0;width:300px;height:200px;background:${hex(PURPLE)};z-index:2147483601"></div>'
        document.body.append(host)
      })
      addEventListener('load', () => setTimeout(() => {
        const under = document.createElement('div')
        under.id = 'CybotCookiebotDialogBodyUnderlay'
        under.style.cssText = 'position:fixed;inset:0;background:rgba(0,0,0,.4);z-index:2147483640'
        const dialog = document.createElement('div')
        dialog.id = 'CybotCookiebotDialog'
        dialog.style.cssText = 'position:fixed;left:440px;top:250px;width:400px;height:300px;background:${hex(GREEN)};z-index:2147483641;display:block'
        document.body.append(under, dialog)
      }, 100))
    </script>`],
  '/drops-the-style/': [200, `<!doctype html><title>Drops</title><style>body { margin: 0; background: #fff }</style>
    ${HEADER}${BODY}
    <script>
      addEventListener('load', () => {
        const box = document.createElement('div')
        box.id = 'cmpbox'
        box.style.cssText = 'position:fixed;left:0;bottom:0;width:480px;height:300px;background:${hex(ORANGE)};z-index:2147483647'
        document.body.append(box)
        // Then the page removes every adopted sheet and changes nothing after: only the check can put the style back.
        setTimeout(() => { document.adoptedStyleSheets = [] }, 300)
      })
    </script>`],
  '/csp/': [200, `<!doctype html><title>Strict CSP</title><link rel="stylesheet" href="/csp.css">
    <header id="site-header"></header>
    <main><h1>The site</h1></main>
    <div id="qc-cmp2-container"><div class="qc-cmp2-box"></div></div>`,
  () => ({ 'Content-Security-Policy': "default-src 'none'; style-src 'self'" })],
  '/csp.css': [200, `body { margin: 0; background: #fff }
    #site-header { position: fixed; top: 0; left: 0; right: 0; height: 80px; background: ${hex(BLUE)} }
    main { padding-top: 120px; height: 3000px }
    .qc-cmp2-box { position: fixed; left: 0; right: 0; bottom: 0; height: 200px; background: ${hex(YELLOW)} }`,
  () => ({ 'Content-Type': 'text/css' })],
  '/scroll/': [200, `<!doctype html><title>Scroll</title><style>body { margin: 0; background: #fff }</style>
    ${HEADER}<main style="padding-top:120px;height:2600px"><h1 style="font:32px sans-serif;margin:0 0 0 40px">The site</h1></main>
    <div id="drawn-at-a-scroll" style="display:none;position:absolute;left:0;top:200px;width:400px;height:200px;background:${hex(BROWN)}"></div>
    <div id="cookie-law-info-bar" style="height:240px;background:${hex(TEAL)}"></div>
    <footer id="site-footer" style="height:240px;background:${hex(NAVY)}"></footer>
    <script>
      let n = 0
      addEventListener('scroll', () => {
        n++
        // First, what this scroll shows: the page marks it when one of the platforms' dialogs is drawn.
        for (const el of document.querySelectorAll('#cmplz-cookiebanner-container, [id^="sp_message_container_"], #cookie-law-info-bar')) {
          if (el.getClientRects().length > 0) document.getElementById('drawn-at-a-scroll').style.display = 'block'
        }
        // Complianz's banner arrives with the first scroll, as a banner shown on scroll does.
        if (!document.getElementById('cmplz-cookiebanner-container')) {
          const c = document.createElement('div')
          c.id = 'cmplz-cookiebanner-container'
          c.innerHTML = '<div class="cmplz-cookiebanner" style="position:fixed;left:0;bottom:0;width:520px;height:260px;background:${hex(PINK)};z-index:2147483646;display:block"></div>'
          document.body.append(c)
        }
        // Sourcepoint's message is taken out and put back at every scroll under a new id, and the page then drops every
        // adopted sheet.
        for (const old of document.querySelectorAll('[id^="sp_message_container_"]')) old.remove()
        const sp = document.createElement('div')
        sp.id = 'sp_message_container_' + n
        sp.style.cssText = 'position:fixed;top:200px;right:0;width:320px;height:320px;background:${hex(CYAN)};z-index:2147483647;display:block'
        document.body.append(sp)
        document.adoptedStyleSheets = []
      }, { passive: true })
    </script>`],
  '/sp-locked/': [200, `<!doctype html><html class="sp-message-open"><title>Locked</title>
    <style>body { margin: 0; background: #fff }</style>${SP_LOCK}
    <body style="padding-bottom: 106px">${HEADER}${TALL}
    <div id="sp_message_container_1511493" aria-modal="true" role="dialog" style="position:fixed;inset:0;z-index:2147483647;background:rgba(0,0,0,.6)">
      <div style="position:absolute;left:375px;top:120px;width:600px;height:600px;background:${hex(PURPLE)}"></div></div></body>`],
  '/sp-own-overflow/': [200, `<!doctype html><html class="sp-message-open"><title>Locked, own overflow</title>
    <style>html { overflow-y: scroll } body { margin: 0; background: #fff }</style>${SP_LOCK}
    ${HEADER}${TALL}
    <div id="own-overflow-changed" style="display:none;position:absolute;left:0;top:300px;width:400px;height:200px;background:${hex(BROWN)}"></div>
    <div id="sp_message_container_1533641" aria-modal="true" role="dialog" style="position:fixed;inset:0;z-index:2147483647;background:rgba(0,0,0,.6)">
      <div style="position:absolute;left:375px;top:120px;width:600px;height:600px;background:${hex(PURPLE)}"></div></div>
    <script>
      // The site's own rule on html stays: the page marks it in the picture if html's overflow is ever not its own.
      const look = () => { if (getComputedStyle(document.documentElement).overflowY !== 'scroll') document.getElementById('own-overflow-changed').style.display = 'block' }
      addEventListener('load', look)
      addEventListener('scroll', look, { passive: true })
    </script>`],
  '/fast-cmp-locked/': [200, `<!doctype html><html data-fast-cmp-locked><title>Fast CMP locked</title>
    <style>body { margin: 0; background: #fff } html[data-fast-cmp-locked] body { position: fixed !important }</style>
    ${HEADER}${TALL}
    <div id="fast-cmp-root"><div style="position:fixed;left:0;right:0;bottom:0;height:300px;background:${hex(GREEN)};z-index:2147483647"></div></div>`],
  '/own-lock/': [200, `<!doctype html><html class="menu-open"><title>Own lock</title>
    <style>body { margin: 0; background: #fff } .menu-open { height: 100vh } .menu-open body { position: fixed; overflow: hidden; top: 0 }</style>
    ${HEADER}${TALL}`],
  '/sp-class-only/': [200, `<!doctype html><html class="sp-message-open"><title>Class only</title>
    <style>body { margin: 0; background: #fff }</style>${SP_LOCK}
    ${HEADER}${TALL}`],
  '/control/': [200, `<!doctype html><title>Control</title><style>body { margin: 0; background: #fff }</style>
    ${HEADER}${BODY}
    <div id="cookie-banner" class="cookie-bar consent" role="dialog" style="position:fixed;left:0;right:0;bottom:0;height:120px;background:${hex(AMBER)};z-index:2147483647">
      We use cookies. <button>OK</button></div>`],
}
const server = http.createServer((req, res) => {
  const page = PAGES[req.url]
  if (!page) { res.writeHead(404); return res.end() }
  res.writeHead(page[0], { 'Content-Type': 'text/html; charset=utf-8', ...(page[2] ? page[2]() : {}) })
  res.end(page[1])
})
await new Promise((r) => server.listen(0, '127.0.0.1', r))
const base = `http://127.0.0.1:${server.address().port}`

// A second Chrome that only decodes the pictures (about:blank, no network): the colour of a 9 by 9 block around a point.
const decoder = await chromeLauncher.launch({ chromePath, chromeFlags: ['--headless=new', '--no-sandbox', '--disable-gpu', '--no-first-run'] })
const target = (await (await fetch(`http://127.0.0.1:${decoder.port}/json/list`)).json()).find((t) => t.type === 'page')
const ws = new WebSocket(target.webSocketDebuggerUrl)
await new Promise((r, j) => { ws.addEventListener('open', r); ws.addEventListener('error', j) })
let nextId = 1
const pending = new Map()
ws.addEventListener('message', (ev) => {
  const msg = JSON.parse(ev.data)
  if (pending.has(msg.id)) { pending.get(msg.id)(msg); pending.delete(msg.id) }
})
const cdp = (method, params) => new Promise((r) => { const id = nextId++; pending.set(id, r); ws.send(JSON.stringify({ id, method, params })) })
async function colours(base64, points) {
  const expression = `(async () => {
    const img = new Image(); img.src = 'data:image/webp;base64,${base64}'; await img.decode()
    const c = document.createElement('canvas'); c.width = img.naturalWidth; c.height = img.naturalHeight
    const x = c.getContext('2d'); x.drawImage(img, 0, 0)
    return { size: [c.width, c.height], at: ${JSON.stringify(points)}.map(([px, py]) => {
      const d = x.getImageData(px - 4, py - 4, 9, 9).data; const s = [0, 0, 0]
      for (let i = 0; i < d.length; i += 4) { s[0] += d[i]; s[1] += d[i + 1]; s[2] += d[i + 2] }
      return s.map((v) => Math.round(v / 81))
    }) }
  })()`
  const r = await cdp('Runtime.evaluate', { expression, awaitPromise: true, returnByValue: true })
  if (r.result?.exceptionDetails) throw new Error('decode failed')
  return r.result.result.value
}

// The capture's picture: its size, the colour at each point of its first screen, and how many pixels of each wanted
// colour the whole picture holds (each channel within 40).
async function look(base64, points, wanted) {
  const expression = `(async () => {
    const img = new Image(); img.src = 'data:image/webp;base64,${base64}'; await img.decode()
    const c = document.createElement('canvas'); c.width = img.naturalWidth; c.height = img.naturalHeight
    const x = c.getContext('2d'); x.drawImage(img, 0, 0)
    const at = ${JSON.stringify(points)}.map(([px, py]) => {
      const d = x.getImageData(px - 4, py - 4, 9, 9).data; const s = [0, 0, 0]
      for (let i = 0; i < d.length; i += 4) { s[0] += d[i]; s[1] += d[i + 1]; s[2] += d[i + 2] }
      return s.map((v) => Math.round(v / 81))
    })
    const wanted = ${JSON.stringify(wanted)}; const counts = wanted.map(() => 0)
    const d = x.getImageData(0, 0, c.width, c.height).data
    for (let i = 0; i < d.length; i += 4) {
      for (let k = 0; k < wanted.length; k++) {
        const w = wanted[k]
        if (Math.abs(d[i] - w[0]) <= 40 && Math.abs(d[i + 1] - w[1]) <= 40 && Math.abs(d[i + 2] - w[2]) <= 40) counts[k]++
      }
    }
    return { size: [c.width, c.height], at, counts }
  })()`
  const r = await cdp('Runtime.evaluate', { expression, awaitPromise: true, returnByValue: true })
  if (r.result?.exceptionDetails) throw new Error('decode failed')
  return r.result.result.value
}

let failed = 0
const expect = (ok, what) => { console.log(`${ok ? 'ok  ' : 'FAIL'} ${what}`); if (!ok) failed++ }
const near = (a, b) => a.every((v, i) => Math.abs(v - b[i]) <= 40)
const draw = (path) => runInChild(new URL('./job-child.mjs', import.meta.url), { kind: 'picture', args: [base + path] },
  { deadlineMs: 70_000 })
const capture = (path) => runInChild(new URL('./job-child.mjs', import.meta.url),
  { kind: 'capture', args: [base + path, 'desktop'] }, { deadlineMs: 170_000 })

// Each fixture: the points read and the colour each must have (or must NOT have, prefixed with '!').
// The last field: whether the page runs any script. Chrome makes a document's script context only when something needs
// one, so on a page that runs no script the early hiding script never runs (early: false) and the check right before
// the picture installs the style (kept: true). A consent platform is itself a script, so its page always has one.
const CASES = [
  ['/platforms/', ['OneTrust', 'Cookiebot', 'Didomi'], [
    ['the site\'s own fixed header stays', [640, 40], BLUE],
    ['OneTrust\'s banner (inline !important, under a more specific !important root rule) is hidden', [640, 740], WHITE],
    ['Cookiebot\'s dialog, added after the load event, is hidden', [640, 400], WHITE],
    ['Didomi\'s notice is hidden', [1130, 220], WHITE],
    ['no backdrop dims the page', [200, 300], WHITE],
  ], true],
  ['/drops-the-style/', ['consentmanager'], [
    ['the site\'s own fixed header stays', [640, 40], BLUE],
    ['the box stays hidden after the page removed the style', [200, 700], WHITE],
  ], true],
  ['/csp/', ['Quantcast Choice'], [
    ['the site\'s own fixed header stays (its stylesheet is allowed)', [640, 40], BLUE],
    ['the dialog is hidden under a strict Content-Security-Policy', [640, 700], WHITE],
  ], false],
  ['/control/', [], [
    ['the site\'s own fixed header stays', [640, 40], BLUE],
    ['the site\'s own cookie bar stays: no platform, nothing hidden', [640, 740], AMBER],
  ], false],
]

// The capture's cases, at its desktop viewport (1350 by 940): the platforms the job must name, points in the first
// screen, the colours that must be in the picture (more than 5,000 pixels), the colours that must be nowhere in it
// (fewer than 50), the least height the page is drawn at, and options: `released`, the scroll locks the job must name
// as released (none unless given), and `height`, an exact height (a page whose own lock is kept is one window tall).
const IN = 5_000
const OUT = 50
const HEADER_STAYS = ['the site\'s own fixed header stays', [640, 40], BLUE]
const CAPTURE_CASES = [
  ['/platforms/', ['OneTrust', 'Cookiebot', 'Didomi'], [HEADER_STAYS, ['no backdrop dims the page', [200, 300], WHITE]],
    [['the site\'s own header', BLUE]],
    [['OneTrust\'s banner', RED], ['Cookiebot\'s dialog', GREEN], ['Didomi\'s notice', PURPLE]], 3000],
  ['/drops-the-style/', ['consentmanager'], [HEADER_STAYS], [['the site\'s own header', BLUE]],
    [['consentmanager\'s box, after the page removed the style', ORANGE]], 3000],
  ['/csp/', ['Quantcast Choice'], [HEADER_STAYS], [['the site\'s own header', BLUE]],
    [['Quantcast Choice\'s box under a strict Content-Security-Policy', YELLOW]], 3000],
  ['/control/', [], [HEADER_STAYS], [['the site\'s own header', BLUE], ['the site\'s own cookie bar', AMBER]], [], 3000],
  ['/scroll/', ['Sourcepoint', 'Complianz', 'CookieYes'], [HEADER_STAYS],
    [['the site\'s own header', BLUE], ['the site\'s own footer, below the first screen', NAVY]],
    [['the page\'s mark that a dialog was drawn at a scroll of the pre-scroll', BROWN],
      ['Complianz\'s banner, shown at the first scroll', PINK],
      ['Sourcepoint\'s message, put back at every scroll with every adopted sheet dropped', CYAN],
      ['CookieYes\'s bar, in the page below the first screen', TEAL]], 2800],
  ['/sp-locked/', ['Sourcepoint'], [HEADER_STAYS, ['the message\'s backdrop is gone', [200, 300], WHITE]],
    [['the site\'s own footer, at the end of the page', ORANGE]], [['Sourcepoint\'s message', PURPLE]], 2900,
    { released: ['Sourcepoint'] }],
  ['/sp-own-overflow/', ['Sourcepoint'], [HEADER_STAYS],
    [['the site\'s own footer, at the end of the page', ORANGE]],
    [['Sourcepoint\'s message', PURPLE], ['the page\'s mark that its own html overflow changed', BROWN]], 2900,
    { released: ['Sourcepoint'] }],
  ['/fast-cmp-locked/', ['Fast CMP'], [HEADER_STAYS], [['the site\'s own footer, at the end of the page', ORANGE]],
    [['Fast CMP\'s dialog', GREEN]], 2900, { released: ['Fast CMP'] }],
  ['/own-lock/', [], [HEADER_STAYS], [['the site\'s own header', BLUE]],
    [['the site\'s own footer, which its own lock keeps out of the one screen drawn', ORANGE]], 940, { height: 940 }],
  ['/sp-class-only/', [], [HEADER_STAYS], [['the site\'s own header', BLUE]],
    [['the site\'s own footer, which the lock keeps out with no Sourcepoint message to hide', ORANGE]], 940, { height: 940 }],
]

try {
  for (const [path, platforms, points, scripted] of CASES) {
    const out = await draw(path)
    const read = await colours(out.data, points.map((p) => p[1]))
    expect(read.size[0] === PICTURE_VIEWPORT.width && read.size[1] === PICTURE_VIEWPORT.height,
      `${path} drawn at 1280 by 800 (${read.size.join(' by ')}), status ${out.status}`)
    points.forEach(([what, at, colour], i) => {
      expect(near(read.at[i], colour), `${path} ${what}: ${JSON.stringify(read.at[i])} at ${at.join(',')}, wanted ${JSON.stringify(colour)}`)
    })
    const c = out.consent
    expect(c && JSON.stringify(c.hidden) === JSON.stringify(platforms),
      `${path} the job names what it hid: ${JSON.stringify(c && c.hidden)}, wanted ${JSON.stringify(platforms)}`)
    expect(c && c.shown === 0, `${path} nothing of a platform is still drawn (shown ${c && c.shown})`)
    expect(c && c.early === scripted,
      `${path} the early script ran: ${c && c.early}, wanted ${scripted} (the page ${scripted ? 'runs' : 'runs no'} script)`)
    expect(c && c.kept === true, `${path} the style is in place when the picture is taken (${JSON.stringify(c)})`)
  }
  for (const [path, platforms, points, present, absent, minHeight, opts = {}] of CAPTURE_CASES) {
    const out = await capture(path)
    const base64 = String(out.data).replace(/^data:image\/webp;base64,/, '')
    const read = await look(base64, points.map((p) => p[1]), [...present, ...absent].map((x) => x[1]))
    expect(read.size[0] === 1350 && read.size[0] === out.width && read.size[1] === out.height
      && (opts.height ? out.height === opts.height : out.height >= minHeight),
      `capture ${path} drawn at 1350 wide and ${opts.height ? `exactly ${opts.height} tall` : `the page's full height, at least ${minHeight}`} (${read.size.join(' by ')}), status ${out.quality?.httpStatus}`)
    points.forEach(([what, at, colour], i) => {
      expect(near(read.at[i], colour), `capture ${path} ${what}: ${JSON.stringify(read.at[i])} at ${at.join(',')}, wanted ${JSON.stringify(colour)}`)
    })
    present.forEach(([what], i) => {
      const n = read.counts[i]
      expect(n > IN, `capture ${path} ${what} is in the picture: ${n} pixels`)
    })
    absent.forEach(([what], i) => {
      const n = read.counts[present.length + i]
      expect(n < OUT, `capture ${path} ${what} is nowhere in the picture: ${n} pixels`)
    })
    const c = out.consent
    expect(c && JSON.stringify(c.hidden) === JSON.stringify(platforms),
      `capture ${path} the job names what it hid: ${JSON.stringify(c && c.hidden)}, wanted ${JSON.stringify(platforms)}`)
    expect(c && c.shown === 0, `capture ${path} nothing of a platform is still drawn (shown ${c && c.shown})`)
    expect(c && c.kept === true, `capture ${path} the style is in place when the page is drawn (${JSON.stringify(c)})`)
    // The capture's own first read of the page (before the pre-scroll) makes the document's script context, so the early
    // script has run before the pre-scroll even on a page that runs no script of its own.
    expect(c && c.early === true, `capture ${path} the style was there before the pre-scroll (early ${c && c.early})`)
    const released = opts.released || []
    expect(c && JSON.stringify(c.released) === JSON.stringify(released),
      `capture ${path} the job names the scroll locks it released: ${JSON.stringify(c && c.released)}, wanted ${JSON.stringify(released)}`)
    expect(out.quality?.graded === true && out.quality?.paintGapBands === 0,
      `capture ${path} the grade sees no paint gap (graded ${out.quality?.graded}, gap bands ${out.quality?.paintGapBands})`)
  }
} catch (err) {
  expect(false, `a job threw: ${err && err.message}`)
} finally {
  ws.close()
  await decoder.kill()
  server.close()
}
console.log(failed ? `${failed} failed` : 'all passed')
process.exit(failed)
