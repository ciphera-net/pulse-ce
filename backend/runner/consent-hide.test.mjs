import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import {
  CONSENT_PLATFORMS, CONSENT_WORLD, CONSENT_HIDE_SCRIPT, CONSENT_CHECK, CONSENT_CHECK_MS, consentHideCss,
  readConsentCheck, CONSENT_SCROLL_LOCKS, CAPTURE_CONSENT_SCRIPT, CAPTURE_CONSENT_CHECK, consentCaptureCss, lockGate,
} from './consent-hide.mjs'
import { PICTURE_LIMITS } from './picture-page.mjs'

const ALL = CONSENT_PLATFORMS.flatMap((p) => p.selectors)

// One selector part: an id, a class, a custom element's tag (it has a hyphen), or an id/class attribute matched by a
// prefix or a substring. Nothing that reads text, nothing that matches every element of a kind.
const PART = String.raw`(?:[a-z][a-z0-9]*-[a-z0-9-]+)?(?:#[A-Za-z][\w-]*|\.[A-Za-z][\w-]*|\[(?:id|class)(?:\^|\*)?="[\w-]+"\])*`
const SELECTOR = new RegExp(String.raw`^(?:div|aside)?${PART}(?: (?:div|aside)?${PART})*$`)

test('every platform is named beside its selectors, and no two share a name or a selector', () => {
  assert.ok(CONSENT_PLATFORMS.length >= 20, 'the list holds the well-known platforms')
  const names = CONSENT_PLATFORMS.map((p) => p.name)
  assert.equal(new Set(names).size, names.length, 'platform names are unique')
  assert.equal(new Set(ALL).size, ALL.length, 'no selector is listed twice')
  for (const p of CONSENT_PLATFORMS) {
    assert.equal(typeof p.name, 'string')
    assert.ok(p.name.trim().length > 2, `a name: ${JSON.stringify(p.name)}`)
    assert.ok(Array.isArray(p.selectors) && p.selectors.length > 0, `${p.name} has selectors`)
    assert.ok(Object.isFrozen(p) && Object.isFrozen(p.selectors), `${p.name} cannot be changed at run time`)
  }
  assert.ok(Object.isFrozen(CONSENT_PLATFORMS))
  for (const name of ['OneTrust', 'Cookiebot', 'Didomi', 'Usercentrics', 'Quantcast Choice', 'TrustArc', 'Sourcepoint',
    'consentmanager', 'Complianz', 'CookieYes', 'iubenda', 'Borlabs Cookie', 'Axeptio', 'Osano', 'Termly', 'Klaro',
    'CookieFirst', 'Cookie Script', 'HubSpot', 'Shopify']) {
    assert.ok(names.includes(name), `${name} is in the list`)
  }
})

test('a selector names a platform\'s own markup: no text, no bare element, nothing generic', () => {
  for (const s of ALL) {
    assert.match(s, SELECTOR, `${s} is a plain id, class, custom tag or id/class attribute selector`)
    // An element is only ever hidden by the platform's markup, never by what it says (no text heuristics).
    assert.equal(/:(?:has|contains|is|where|not)\(|\*=\s*"?cookie|aria-|title|alt=|role=|\binnerText\b/i.test(s), false, s)
    // Something of the platform's own in every part: no part is only a common word, so a site's own element with a
    // generic name never matches.
    const tokens = s.match(/[#.][\w-]+|"[\w-]+"|^[a-z][\w-]*/g) || []
    assert.ok(tokens.length > 0, s)
    const specific = tokens.some((t) => t.replace(/^[#."]|"$/g, '').length >= 5 && !/^(cookie|consent|banner|notice|modal|overlay|dialog|popup)$/i.test(t.replace(/^[#."]|"$/g, '')))
    assert.ok(specific, `${s} carries a platform's own name`)
  }
  // The generic names a site uses for its own notice are never selectors on their own.
  for (const generic of ['.cookie-notice', '#cookie-notice', '.cookie-banner', '#cookie-banner', '.consent', '#consent',
    'dialog', '[role="dialog"]', '.modal', '.overlay', '#hu']) {
    assert.equal(ALL.includes(generic), false, `${generic} would hide a site's own element`)
  }
})

test('the style hides each selector with display: none !important inside its own cascade layer, and nothing else', () => {
  const css = consentHideCss()
  assert.ok(css.startsWith('@layer pulse-picture-consent {\n'), 'inside a layer, so an !important outside one cannot win')
  assert.ok(css.endsWith('\n}'))
  const rules = css.split('\n').slice(1, -1)
  assert.equal(rules.length, ALL.length, 'one rule per selector, so a selector Chrome cannot parse loses only its own')
  rules.forEach((rule, i) => assert.equal(rule, `  ${ALL[i]} { display: none !important; }`))
  // Display only: every declaration block is that one declaration (no scroll, opacity or pointer-events change).
  const blocks = css.slice(css.indexOf('{') + 1, css.lastIndexOf('}')).match(/\{[^}]*\}/g) || []
  assert.equal(blocks.length, ALL.length)
  for (const b of blocks) assert.equal(b, '{ display: none !important; }')
  // Braces balance (a broken rule would swallow the layer's end).
  assert.equal((css.match(/\{/g) || []).length, (css.match(/\}/g) || []).length)
  // And the script carries exactly this style.
  assert.ok(CONSENT_HIDE_SCRIPT.includes(JSON.stringify(css)))
  assert.ok(CONSENT_CHECK.includes(JSON.stringify(css)))
})

// A document the hiding script and the check run against, with only what they use: the adopted sheets, a
// MutationObserver, the two load events, querySelectorAll and getComputedStyle.
function fakePage({ top = true, elements = {}, htmlMatches = [] } = {}) {
  const listeners = { DOMContentLoaded: [], load: [] }
  const observers = []
  class CSSStyleSheet {
    replaceSync(text) { this.text = text }
  }
  const document = {
    adoptedStyleSheets: [],
    addEventListener: (ev, fn) => listeners[ev]?.push(fn),
    querySelectorAll: (sel) => elements[sel] || [],
    documentElement: { matches: (sel) => htmlMatches.includes(sel) },
  }
  const window = {
    addEventListener: (ev, fn) => listeners[ev]?.push(fn),
  }
  window.top = top ? window : {}
  class MutationObserver {
    constructor(fn) { this.fn = fn }
    observe(target, opts) { observers.push({ fn: this.fn, target, opts }) }
  }
  const getComputedStyle = (el) => ({
    display: document.adoptedStyleSheets.some((s) => s.text && s.text.includes(`${el.selector} { display: none !important; }`))
      ? 'none' : el.display,
  })
  const run = (source) => new Function('window', 'document', 'CSSStyleSheet', 'MutationObserver', 'getComputedStyle',
    `return ${source}`)(window, document, CSSStyleSheet, MutationObserver, getComputedStyle)
  const fire = (ev) => listeners[ev].forEach((fn) => fn())
  const mutate = () => observers.forEach((o) => o.fn([]))
  return { window, document, observers, run, fire, mutate }
}

test('the script adopts the style at the document\'s start and puts it back whenever the page removes it', () => {
  const page = fakePage()
  page.run(CONSENT_HIDE_SCRIPT)
  assert.equal(page.document.adoptedStyleSheets.length, 1)
  const [sheet] = page.document.adoptedStyleSheets
  assert.equal(sheet.text, consentHideCss())
  // It watches the whole document for changes.
  assert.equal(page.observers.length, 1)
  assert.equal(page.observers[0].target, page.document)
  assert.deepEqual(page.observers[0].opts, { childList: true, subtree: true })
  // The page replaces the list: the next change to its DOM puts the sheet back, and never twice.
  page.document.adoptedStyleSheets = []
  page.mutate()
  assert.deepEqual(page.document.adoptedStyleSheets, [sheet])
  page.mutate()
  assert.equal(page.document.adoptedStyleSheets.length, 1)
  // So do both load events, and the page's own sheets stay where they were.
  const own = { text: 'the page\'s own' }
  page.document.adoptedStyleSheets = [own]
  page.fire('DOMContentLoaded')
  assert.deepEqual(page.document.adoptedStyleSheets, [own, sheet])
  page.document.adoptedStyleSheets = [own]
  page.fire('load')
  assert.deepEqual(page.document.adoptedStyleSheets, [own, sheet])
  // Run again in the same document (it never is; the check runs its source too): nothing is added twice.
  page.run(CONSENT_HIDE_SCRIPT)
  assert.equal(page.document.adoptedStyleSheets.length, 2)
  assert.equal(page.observers.length, 1)
})

test('a frame inside the page is never touched', () => {
  const frame = fakePage({ top: false })
  frame.run(CONSENT_HIDE_SCRIPT)
  assert.deepEqual(frame.document.adoptedStyleSheets, [])
  assert.equal(frame.observers.length, 0)
})

test('the check puts the style back, names the platforms it hides, and counts what is still drawn', () => {
  const el = (selector, display = 'block') => ({ selector, display })
  const elements = {
    '#onetrust-consent-sdk': [el('#onetrust-consent-sdk')],
    '#didomi-host': [el('#didomi-host')],
    '.cookiefirst-root': [el('.cookiefirst-root', 'none')],
  }
  const page = fakePage({ elements })
  page.run(CONSENT_HIDE_SCRIPT)
  page.document.adoptedStyleSheets = [] // the page removed it and changed nothing since
  const out = page.run(CONSENT_CHECK)
  assert.deepEqual(out, { hidden: ['OneTrust', 'Didomi', 'CookieFirst'], shown: 0, early: true, kept: true })
  assert.equal(page.document.adoptedStyleSheets.length, 1, 'the check put the sheet back')

  // Without the early script (it never ran in this document) the check installs the style itself.
  const late = fakePage({ elements })
  const out2 = late.run(CONSENT_CHECK)
  assert.deepEqual(out2, { hidden: ['OneTrust', 'Didomi', 'CookieFirst'], shown: 0, early: false, kept: true })

  // An element the style does not reach (a platform's own inline !important) is counted as still drawn...
  const stubborn = fakePage({ elements: { '#CybotCookiebotDialog': [{ selector: 'inline', display: 'block' }] } })
  stubborn.run(CONSENT_HIDE_SCRIPT)
  assert.deepEqual(stubborn.run(CONSENT_CHECK), { hidden: ['Cookiebot'], shown: 1, early: true, kept: true })
  // ...unless an element above it is hidden: then nothing of it is drawn.
  const root = el('#onetrust-consent-sdk')
  const nested = fakePage({ elements: {
    '#onetrust-consent-sdk': [root],
    '#onetrust-banner-sdk': [{ selector: 'inline', display: 'block', parentElement: root }],
  } })
  nested.run(CONSENT_HIDE_SCRIPT)
  assert.deepEqual(nested.run(CONSENT_CHECK), { hidden: ['OneTrust'], shown: 0, early: true, kept: true })

  // A page with none of them: nothing named, nothing counted.
  const clean = fakePage()
  clean.run(CONSENT_HIDE_SCRIPT)
  assert.deepEqual(clean.run(CONSENT_CHECK), { hidden: [], shown: 0, early: true, kept: true })
})

test('the script and the check only read the page and set its adopted sheets: nothing is clicked or changed', () => {
  for (const src of [CONSENT_HIDE_SCRIPT, CONSENT_CHECK, CAPTURE_CONSENT_SCRIPT, CAPTURE_CONSENT_CHECK]) {
    // They parse as JavaScript.
    assert.doesNotThrow(() => new Function(src))
    for (const forbidden of ['.click(', 'dispatchEvent', '.submit(', '.focus(', 'remove(', 'setAttribute', 'innerHTML',
      '.style.', 'localStorage', 'document.cookie', 'fetch(', 'XMLHttpRequest', 'postMessage', '__tcfapi', 'location']) {
      assert.equal(src.includes(forbidden), false, `${forbidden} in ${src.slice(0, 30)}…`)
    }
  }
  // Each script's one write is the adopted list (the capture's releases a lock by its style, never by a write).
  assert.equal((CONSENT_HIDE_SCRIPT.match(/document\.adoptedStyleSheets\s*=/g) || []).length, 1)
  assert.equal((CAPTURE_CONSENT_SCRIPT.match(/document\.adoptedStyleSheets\s*=/g) || []).length, 1)
  const src = readFileSync(new URL('./consent-hide.mjs', import.meta.url), 'utf8')
  assert.equal(/--remote-allow-origins/.test(src), false)
})

test('the job keeps only platform names from the list, and counts', () => {
  assert.deepEqual(readConsentCheck({ hidden: ['OneTrust', 'OneTrust', 'Didomi'], shown: 2, early: true, kept: true }),
    { hidden: ['OneTrust', 'Didomi'], shown: 2, early: true, kept: true, released: [] })
  // A name that is not a platform's (anything a page could make up) never reaches a log line.
  assert.deepEqual(readConsentCheck({ hidden: ['OneTrust', 'https://example.com/', '<b>', 42, null], shown: 0 }),
    { hidden: ['OneTrust'], shown: 0, early: false, kept: false, released: [] })
  // The capture's check names released locks: only names from CONSENT_SCROLL_LOCKS, once each.
  assert.deepEqual(readConsentCheck({ hidden: ['Sourcepoint'], shown: 0, early: true, kept: true,
    released: ['Sourcepoint', 'Sourcepoint', 'OneTrust', '<b>', 7] }).released, ['Sourcepoint'])
  assert.deepEqual(readConsentCheck({ hidden: [], shown: 0, released: 'Sourcepoint' }).released, [])
  assert.equal(readConsentCheck({ hidden: [], shown: -1 }).shown, null)
  assert.equal(readConsentCheck({ hidden: [], shown: 1.5 }).shown, null)
  assert.equal(readConsentCheck({ hidden: [], shown: '3' }).shown, null)
  assert.equal(readConsentCheck({ hidden: [], shown: 1e9 }).shown, 1000)
  for (const bad of [null, undefined, 'OneTrust', 7, [], { hidden: 'OneTrust' }, {}]) {
    assert.equal(readConsentCheck(bad), null, JSON.stringify(bad))
  }
})

// The job's source, its functions cut out by name (the tests above cover the module; these cover its use).
const JOB = readFileSync(new URL('./job-child.mjs', import.meta.url), 'utf8')
const fn = (name) => {
  const start = JOB.indexOf(`async function ${name}(`)
  assert.ok(start > 0, `${name} is where this test looks for it`)
  const next = JOB.indexOf('\nasync function ', start + 10)
  const end = JOB.indexOf('\n// ---', start)
  return JOB.slice(start, Math.min(...[next, end].filter((i) => i > start)))
}

test('the picture adds the hiding script before it opens the page, and checks it right before the screenshot', () => {
  const run = fn('runPicture')
  const add = run.indexOf("cdp.send('Page.addScriptToEvaluateOnNewDocument', { source: CONSENT_HIDE_SCRIPT, worldName: CONSENT_WORLD })")
  const nav = run.indexOf('navigateAndWaitForLoad(cdp, url')
  const settle = run.indexOf('await sleep(PICTURE_LIMITS.settleMs)')
  const check = run.indexOf('const consent = await checkConsent(cdp, mainFrameId)')
  const shot = run.indexOf("cdp.send('Page.captureScreenshot'")
  assert.ok(add > 0, 'the hiding script is added')
  assert.ok(add < nav, 'before the page is opened, so it runs at the document\'s start')
  assert.ok(settle < check && check < shot, 'the check runs after the settle and before the screenshot')
  assert.match(run, /\n {8}consent,\n/, 'the job reports the check')
  // The check runs in the script's own world and through readConsentCheck, bounded in time.
  const checkFn = fn('checkConsent')
  assert.match(checkFn, /Page\.createIsolatedWorld', \{ frameId, worldName: CONSENT_WORLD \}/)
  assert.match(checkFn, /readConsentCheck\(/)
  assert.match(checkFn, /CONSENT_CHECK_MS/)
  // The hardening is unchanged: the same flags, and nothing else launches Chrome here.
  assert.match(run, /launchChrome\(PICTURE_CHROME_FLAGS\)/)
})

test('the capture adds the hiding script before it opens the page, and checks it after the pre-scroll, before the page is measured and drawn', () => {
  const run = fn('runCdpCapture')
  const add = run.indexOf("cdp.send('Page.addScriptToEvaluateOnNewDocument', { source: CAPTURE_CONSENT_SCRIPT, worldName: CONSENT_WORLD })")
  const nav = run.indexOf('navigateAndWaitForLoad(cdp, url')
  const scroll = run.indexOf('window.scrollTo(0, ${y})')
  const top = run.indexOf("expression: 'window.scrollTo(0, 0)'")
  const neutralised = run.indexOf('const neutralisedAfter = await evalValue(cdp, NEUTRALISE_CONTENT_VISIBILITY')
  const check = run.indexOf('const consent = await checkConsent(cdp, navFrameId, CAPTURE_CONSENT_CHECK)')
  const measure = run.indexOf("const second = await cdp.send('Page.getLayoutMetrics')")
  const census = run.indexOf('const census = await evalValue(cdp, DOM_INK_BY_BAND')
  const shot = run.indexOf("cdp.send('Page.captureScreenshot'")
  assert.ok(add > 0, 'the hiding script is added')
  assert.ok(add < nav, 'before the page is opened, so it runs at the document\'s start and holds through the pre-scroll')
  assert.ok(nav < scroll && scroll < top && top < neutralised && neutralised < check, 'the check runs after the pre-scroll')
  assert.ok(check < measure && measure < census && census < shot, 'and before the height, the census and the screenshot')
  assert.equal((run.match(/checkConsent\(/g) || []).length, 1, 'one check')
  assert.match(run, /\n {8}consent,\n/, 'the job reports the check')
  // Everything else the capture does stays: its own Chrome, its viewports, the full-height screenshot and its grade.
  assert.match(run, /const chrome = await launchChrome\(\)\n/)
  assert.match(run, /cdp\.send\('Emulation\.setDeviceMetricsOverride', vp\)/)
  assert.match(run, /captureBeyondViewport: true,\n {8}clip: \{ x: 0, y: 0, width: vp\.width, height, scale: 1 \},/)
  assert.match(run, /const quality = await gradeCapture\(cdp, shot\.data, census, renderSkipped, vp\.deviceScaleFactor\)/)
})

test('the scan, the install check, the PDF and Lighthouse hide nothing; only the capture releases a lock', () => {
  for (const name of ['runScan', 'runVerify', 'runLighthouse', 'runCdpPdf']) {
    assert.equal(/CONSENT_|checkConsent|addScriptToEvaluateOnNewDocument', \{ source: (CAPTURE_)?CONSENT/.test(fn(name)), false, name)
  }
  assert.equal((JOB.match(/CONSENT_HIDE_SCRIPT/g) || []).length, 2, 'imported once, used by the picture')
  assert.equal((JOB.match(/CAPTURE_CONSENT_SCRIPT/g) || []).length, 2, 'imported once, used by the capture')
  assert.equal((JOB.match(/CAPTURE_CONSENT_CHECK/g) || []).length, 2, 'imported once, used by the capture')
  assert.equal((JOB.match(/await checkConsent\(/g) || []).length, 2, 'checked by the picture and the capture only')
  assert.equal(/CAPTURE_CONSENT/.test(fn('runPicture')), false, 'the picture releases nothing: it draws the first screen')
  assert.equal(/CONSENT_HIDE_SCRIPT/.test(fn('runCdpCapture')), false)
})

test('the check fits the picture\'s budget', () => {
  assert.ok(CONSENT_CHECK_MS <= 2_000)
  assert.ok(PICTURE_LIMITS.loadEventMs + PICTURE_LIMITS.settleMs + CONSENT_CHECK_MS + 5_000 <= PICTURE_LIMITS.budgetMs)
  assert.equal(CONSENT_WORLD, 'pulse-picture-consent')
})

test('the server logs the hidden platforms by name through readConsentCheck, and never sends them on', () => {
  const src = readFileSync(new URL('./server.mjs', import.meta.url), 'utf8')
  const start = src.indexOf("if (mode === 'picture') {")
  const end = src.indexOf("if (mode === 'verify') {", start)
  const branch = src.slice(start, end).split('\n').map((l) => l.replace(/\/\/.*$/, '')).join('\n')
  assert.match(branch, /const consent = readConsentCheck\(picture\.consent\)/)
  assert.match(branch, /consent_hidden: consent \? consent\.hidden : null/)
  assert.match(branch, /consent_shown: consent \? consent\.shown : null/)
  assert.match(branch, /const answer = \{ data: picture\.data, width: picture\.width, height: picture\.height, status: picture\.status \}/)
  assert.equal((branch.match(/picture\.consent/g) || []).length, 1, 'read once, for the log line')
})

test('the server logs the platforms the capture hid through readConsentCheck, and never sends them on', () => {
  const src = readFileSync(new URL('./server.mjs', import.meta.url), 'utf8')
  const start = src.indexOf("if (mode === 'capture') {")
  const end = src.indexOf('const lhr = await serialize(', start)
  assert.ok(start > 0 && end > start, 'the capture branch is where this test looks for it')
  const branch = src.slice(start, end).split('\n').map((l) => l.replace(/\/\/.*$/, '')).join('\n')
  assert.match(branch, /const consent = readConsentCheck\(shot\.consent\)/)
  assert.match(branch, /consent_hidden: consent \? consent\.hidden : null/)
  assert.match(branch, /consent_shown: consent \? consent\.shown : null/)
  assert.match(branch, /consent_released: consent \? consent\.released : null/)
  assert.equal((branch.match(/shot\.consent/g) || []).length, 1, 'read once, for the log line')
  // The answer to pulse-backend is built field by field and carries no consent.
  const answer = branch.slice(branch.indexOf('return send(res, 200'))
  assert.match(answer, /quality: shot\.quality,/)
  assert.doesNotMatch(answer, /consent/)
})


const INITIAL = { position: 'static', overflow: 'visible', top: 'auto', height: 'auto' }
const words = (text) => new Set(String(text).toLowerCase().split(/[^a-z0-9]+/).filter((w) => w.length >= 2))

test('each scroll lock names a platform, keys on that platform\'s own mark on html, and sets only its own properties back to their initial values', () => {
  const names = CONSENT_SCROLL_LOCKS.map((l) => l.name)
  assert.equal(new Set(names).size, names.length, 'one entry per platform')
  assert.deepEqual(names, ['Sourcepoint', 'Fast CMP'])
  for (const lock of CONSENT_SCROLL_LOCKS) {
    const platform = CONSENT_PLATFORMS.find((p) => p.name === lock.name)
    assert.ok(platform, `${lock.name} is a platform of the list`)
    // The root is html with one class or attribute, and that mark is the platform's own: it shares a word with the
    // platform's selectors (a site's own class cannot be a lock's root).
    const m = /^html(?:\.([a-z][\w-]*)|\[([a-z][\w-]*)\])$/.exec(lock.root)
    assert.ok(m, `${lock.root} is html with one class or attribute`)
    const mark = words(m[1] || m[2])
    assert.ok(platform.selectors.some((sel) => [...words(sel)].some((w) => mark.has(w) && w !== 'html')),
      `${lock.root} carries ${lock.name}'s own name`)
    // Only the lock's own properties, each back to its initial value.
    assert.ok(lock.html || lock.body)
    for (const part of ['html', 'body']) {
      for (const [k, v] of Object.entries(lock[part] || {})) assert.equal(v, INITIAL[k], `${lock.name} ${part} ${k}`)
    }
    for (const k of Object.keys(lock.html || {})) assert.ok(['height'].includes(k), k)
    for (const k of Object.keys(lock.body || {})) assert.ok(['position', 'overflow', 'top'].includes(k), k)
  }
})

test('the capture\'s style is the picture\'s, then each lock\'s release, gated by its mark and its platform\'s dialog', () => {
  const picture = consentHideCss()
  const capture = consentCaptureCss()
  assert.ok(capture.startsWith(picture.slice(0, -2)), 'the hiding rules come first, unchanged')
  const extra = capture.slice(picture.length - 2, -2).split('\n').filter(Boolean)
  const want = []
  for (const lock of CONSENT_SCROLL_LOCKS) {
    const platform = CONSENT_PLATFORMS.find((p) => p.name === lock.name)
    assert.equal(lockGate(lock), `${lock.root}:has(${platform.selectors.join(', ')})`)
    const decl = (props) => Object.entries(props).map(([k, v]) => `${k}: ${v} !important;`).join(' ')
    if (lock.html) want.push(`  ${lockGate(lock)} { ${decl(lock.html)} }`)
    if (lock.body) want.push(`  ${lockGate(lock)} body { ${decl(lock.body)} }`)
  }
  assert.deepEqual(extra, want)
  assert.ok(capture.endsWith('\n}') && capture.startsWith('@layer pulse-picture-consent {\n'), 'inside the same layer')
  assert.equal((capture.match(/\{/g) || []).length, (capture.match(/\}/g) || []).length)
  for (const rule of extra) assert.ok(rule.includes(':has('), 'every release waits for the platform\'s dialog')
  // The capture's script and check carry this style; the picture's carry none of it.
  assert.ok(CAPTURE_CONSENT_SCRIPT.includes(JSON.stringify(capture)))
  assert.ok(CAPTURE_CONSENT_CHECK.includes(JSON.stringify(capture)))
  for (const src of [CONSENT_HIDE_SCRIPT, CONSENT_CHECK]) assert.equal(src.includes(':has('), false)
})

test('the capture\'s check names the locks it released, only where the platform\'s dialog is in the page', () => {
  const el = (selector, display = 'block') => ({ selector, display })
  const sp = CONSENT_SCROLL_LOCKS.find((l) => l.name === 'Sourcepoint')
  const elements = { 'div[id^="sp_message_container_"]': [el('div[id^="sp_message_container_"]')] }
  // Its mark on html and its message in the page: hidden and released.
  const locked = fakePage({ elements, htmlMatches: [lockGate(sp)] })
  locked.run(CAPTURE_CONSENT_SCRIPT)
  assert.deepEqual(locked.run(CAPTURE_CONSENT_CHECK),
    { hidden: ['Sourcepoint'], shown: 0, early: true, kept: true, released: ['Sourcepoint'] })
  // A page whose html matches no gate (no known platform, or a platform's class with no dialog): nothing released.
  const plain = fakePage()
  plain.run(CAPTURE_CONSENT_SCRIPT)
  assert.deepEqual(plain.run(CAPTURE_CONSENT_CHECK), { hidden: [], shown: 0, early: true, kept: true, released: [] })
  // The picture's check never names a release.
  const picture = fakePage({ elements, htmlMatches: [lockGate(sp)] })
  picture.run(CONSENT_HIDE_SCRIPT)
  assert.equal('released' in picture.run(CONSENT_CHECK), false)
})
