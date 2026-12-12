// Local harness for the capture hazard fixtures. NOT a *.test.mjs on purpose —
// `node --test` runs on node:22-alpine in CI, which has no browser, and a
// skipped suite reports as a pass. See testdata/hazards/README.md.
//
//   node capture-hazards.e2e.mjs
//   CHROME_PATH=/path/to/chrome node capture-hazards.e2e.mjs
//
// Exit code is the number of failed expectations, so it is usable as a gate
// anywhere a browser IS available.

import { spawn } from 'node:child_process'
import { mkdtempSync, existsSync } from 'node:fs'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { fileURLToPath } from 'node:url'
import {
  NEUTRALISE_CONTENT_VISIBILITY,
  RENDER_SKIPPED_BY_BAND,
  DOM_INK_BY_BAND,
  gradeExpression,
  paintGap,
} from './capture-page.mjs'

const CHROME_CANDIDATES = [
  process.env.CHROME_PATH,
  '/Applications/Google Chrome.app/Contents/MacOS/Google Chrome',
  '/usr/bin/google-chrome',
  '/usr/bin/chromium',
  '/usr/bin/chromium-browser',
].filter(Boolean)

const chromePath = CHROME_CANDIDATES.find((p) => existsSync(p))
if (!chromePath) {
  // 🔴 A HARD FAILURE, never a skip. A harness that shrugs when it cannot find a
  // browser is indistinguishable from one that ran and found nothing wrong.
  console.error('no Chrome found. Set CHROME_PATH. Tried:\n  ' + CHROME_CANDIDATES.join('\n  '))
  process.exit(2)
}

const VP = { width: 1350, height: 940, deviceScaleFactor: 1, mobile: false }
const sleep = (ms) => new Promise((r) => setTimeout(r, ms))

// Every expectation is a PAIR where it can be: the hazard must be caught AND the
// legitimate page must not be. A harness that only proves the alarm rings would
// pass for an alarm that is always ringing.
// expectSkipped is Chrome's own checkVisibility verdict: how many bands still
// hold content it refuses to render. It is the exact signal; expectGap is the
// statistical one. Naming both per case is what proves they are not redundant.
const CASES = [
  { file: 'content-visibility.html', neutralise: true, expectGap: false, expectSkipped: false, note: 'the shipped path renders it clean' },
  { file: 'content-visibility.html', neutralise: false, expectGap: true, expectSkipped: true, note: 'without the neutraliser it is the 04-09 bug' },
  { file: 'reveal-rehide.html', neutralise: true, expectGap: true, expectSkipped: false, note: 'the neutraliser cannot fix this; only the GRADE catches it' },
  { file: 'legit-minimalist.html', neutralise: true, expectGap: false, expectSkipped: false, note: '1400px design gaps are not damage' },
  { file: 'legit-dark-band.html', neutralise: true, expectGap: false, expectSkipped: false, note: 'a 2200px solid band is not damage' },
  { file: 'legit-gradient.html', neutralise: true, expectGap: false, expectSkipped: false, note: 'a gradient reads 100% blank row-wise and is fine' },
  // 🔴 THE FALSE POSITIVE THAT NEARLY SHIPPED. Closed accordion panels styled
  // content-visibility:hidden + contain-intrinsic-size have a box, no boxed
  // children and readable textContent — indistinguishable from a render-skipped
  // section to a census that does not ask WHY the content is absent. It scored
  // 0.727 and would have been refused every 6h forever, invisibly to the
  // customer. expectSkipped is TRUE here: Chrome's own check reports deliberate
  // hiding as skipped, which is exactly why that signal is not a gate.
  { file: 'legit-accordion-hidden.html', neutralise: true, expectGap: false, expectSkipped: true, note: 'a closed content-visibility:hidden accordion is not damage' },
  // A plain <details> FAQ, for the same reason: Chrome reports closed <details>
  // content as not-visible with no content-visibility in the CSS at all.
  { file: 'legit-details-faq.html', neutralise: true, expectGap: false, expectSkipped: true, note: 'closed <details> panels are not damage' },
]

function connectCdp(wsUrl) {
  return new Promise((resolve, reject) => {
    const ws = new WebSocket(wsUrl)
    let nextId = 1
    const pending = new Map()
    const failAll = (e) => { for (const { rej } of pending.values()) rej(e); pending.clear() }
    ws.addEventListener('open', () => resolve(api))
    ws.addEventListener('error', () => { const e = new Error('cdp error'); failAll(e); reject(e) })
    ws.addEventListener('close', () => failAll(new Error('cdp closed')))
    ws.addEventListener('message', (ev) => {
      const m = JSON.parse(ev.data)
      if (m.id && pending.has(m.id)) {
        const { res, rej } = pending.get(m.id); pending.delete(m.id)
        m.error ? rej(new Error(m.error.message)) : res(m.result)
      }
    })
    const api = {
      send: (method, params = {}) => new Promise((res, rej) => {
        const id = nextId++; pending.set(id, { res, rej }); ws.send(JSON.stringify({ id, method, params }))
      }),
      close: () => { try { ws.close() } catch { /* gone */ } },
    }
  })
}

async function run({ file, neutralise }) {
  const profile = mkdtempSync(join(tmpdir(), 'hazard-'))
  const port = 9222 + Math.floor(Math.random() * 500)
  const chrome = spawn(chromePath, [
    '--headless=new', `--remote-debugging-port=${port}`, `--user-data-dir=${profile}`,
    '--no-sandbox', '--disable-gpu', '--disable-extensions', '--no-first-run', '--no-default-browser-check',
  ], { stdio: 'ignore' })
  try {
    let list
    for (let i = 0; i < 120 && !list; i++) {
      try { const r = await fetch(`http://127.0.0.1:${port}/json/list`); if (r.ok) list = await r.json() } catch { /* not up yet */ }
      if (!list) await sleep(200)
    }
    if (!list) throw new Error('chrome never came up')
    const cdp = await connectCdp(list.find((t) => t.type === 'page').webSocketDebuggerUrl)
    const ev = async (expression) => {
      const r = await cdp.send('Runtime.evaluate', { expression, returnByValue: true, awaitPromise: true })
      if (r.exceptionDetails) throw new Error(JSON.stringify(r.exceptionDetails).slice(0, 300))
      return r.result.value
    }
    try {
      const url = 'file://' + fileURLToPath(new URL(`./testdata/hazards/${file}`, import.meta.url))
      await cdp.send('Page.enable')
      await cdp.send('Emulation.setDeviceMetricsOverride', VP)
      await cdp.send('Page.navigate', { url })
      await sleep(1500)
      let neutralised = 0
      if (neutralise) { neutralised = await ev(NEUTRALISE_CONTENT_VISIBILITY); await sleep(300) }
      const first = await cdp.send('Page.getLayoutMetrics')
      const measured = Math.ceil(first.cssContentSize.height)
      for (let y = VP.height; y < Math.min(measured, 16000); y += VP.height) {
        await ev(`window.scrollTo(0, ${y})`); await sleep(300)
      }
      await ev('window.scrollTo(0, 0)'); await sleep(1200)
      if (neutralise) { neutralised += await ev(NEUTRALISE_CONTENT_VISIBILITY); await sleep(300) }
      const m = await cdp.send('Page.getLayoutMetrics')
      const height = Math.max(VP.height, Math.min(Math.ceil(m.cssContentSize.height), 16000))
      const census = await ev(DOM_INK_BY_BAND)
      if (!census || census.ok !== true) throw new Error('dom census did not run')
      const renderSkipped = await ev(RENDER_SKIPPED_BY_BAND)
      const shot = await cdp.send('Page.captureScreenshot', {
        format: 'webp', quality: 82, captureBeyondViewport: true,
        clip: { x: 0, y: 0, width: VP.width, height, scale: 1 },
      })
      // The hidden-panel check needs the pixels, so grade and probe together.
      await cdp.send('Page.navigate', { url: 'about:blank' }); await sleep(200)
      const bands = await ev(gradeExpression(`data:image/webp;base64,${shot.data}`))
      const secret = await ev(`(async () => {
        const img = new Image(); img.src = ${JSON.stringify(`data:image/webp;base64,${shot.data}`)}
        await img.decode()
        const c = document.createElement('canvas'); c.width = 64; c.height = img.naturalHeight
        const ctx = c.getContext('2d', { willReadFrequently: true })
        ctx.drawImage(img, 0, 0, 64, img.naturalHeight)
        const d = ctx.getImageData(0, 0, 64, img.naturalHeight).data
        let green = 0
        for (let i = 0; i < d.length; i += 4) if (d[i+1] > d[i] + 40 && d[i+1] > d[i+2] + 40) green++
        return green
      })()`)
      return {
        neutralised, height, secretPixels: secret,
        renderSkippedBands: renderSkipped ? renderSkipped.bands : null,
        renderSkippedElements: renderSkipped ? renderSkipped.elements : null,
        frames: census.frames,
        ...paintGap(census.bands, bands),
      }
    } finally { cdp.close() }
  } finally { chrome.kill('SIGKILL') }
}

async function runGeometry(expr, neutralise) {
  const profile = mkdtempSync(join(tmpdir(), 'geom-'))
  const port = 9722 + Math.floor(Math.random() * 400)
  const chrome = spawn(chromePath, [
    '--headless=new', `--remote-debugging-port=${port}`, `--user-data-dir=${profile}`,
    '--no-sandbox', '--disable-gpu', '--disable-extensions', '--no-first-run', '--no-default-browser-check',
  ], { stdio: 'ignore' })
  try {
    let list
    for (let i = 0; i < 120 && !list; i++) {
      try { const r = await fetch(`http://127.0.0.1:${port}/json/list`); if (r.ok) list = await r.json() } catch { /* not up */ }
      if (!list) await sleep(200)
    }
    if (!list) throw new Error('chrome never came up')
    const cdp = await connectCdp(list.find((t) => t.type === 'page').webSocketDebuggerUrl)
    const ev = async (expression) => {
      const r = await cdp.send('Runtime.evaluate', { expression, returnByValue: true, awaitPromise: true })
      if (r.exceptionDetails) throw new Error(JSON.stringify(r.exceptionDetails).slice(0, 200))
      return r.result.value
    }
    try {
      await cdp.send('Page.enable')
      await cdp.send('Emulation.setDeviceMetricsOverride', VP)
      await cdp.send('Page.navigate', { url: 'file://' + fileURLToPath(new URL('./testdata/hazards/containment.html', import.meta.url)) })
      await sleep(1200)
      if (neutralise) { await ev(NEUTRALISE_CONTENT_VISIBILITY); await sleep(300) }
      return await ev(expr)
    } finally { cdp.close() }
  } finally { chrome.kill('SIGKILL') }
}

let failures = 0
const fail = (msg) => { failures++; console.log(`  ✗ ${msg}`) }
const pass = (msg) => console.log(`  ✓ ${msg}`)

for (const c of CASES) {
  const label = `${c.file} ${c.neutralise ? '(neutralised)' : '(raw)'} — ${c.note}`
  console.log(label)
  let r
  try { r = await run(c) } catch (err) { fail(`threw: ${err.message}`); continue }
  const gapped = r.paintGapBands >= 3 && r.bandsExpectingInk >= 5 && r.gapShare >= 0.15
  const skipped = (r.renderSkippedBands ?? 0) >= 3
  console.log(`    bands=${r.bands} expecting=${r.bandsExpectingInk} gaps=${r.paintGapBands} share=${r.gapShare} skippedBands=${r.renderSkippedBands} neutralised=${r.neutralised}`)
  if (r.renderSkippedBands === null) fail('checkVisibility({contentVisibilityAuto}) is unavailable in this Chrome — the exact signal is silently absent')
  if (gapped !== c.expectGap) fail(`expected ${c.expectGap ? 'a paint gap' : 'no paint gap'}, got share=${r.gapShare}`)
  else pass(c.expectGap ? 'paint gap caught' : 'no false positive')
  if (skipped !== c.expectSkipped) fail(`expected Chrome to report ${c.expectSkipped ? 'skipped content' : 'nothing skipped'}, got ${r.renderSkippedBands} bands / ${r.renderSkippedElements} elements`)
  else pass(c.expectSkipped ? "Chrome's own check caught it" : 'Chrome reports nothing skipped')

  // The safety property, asserted wherever the fixture carries a hidden panel.
  if (c.file === 'content-visibility.html') {
    if (r.secretPixels > 10) fail(`hidden panel LEAKED into the capture (${r.secretPixels} marker pixels) — the neutraliser is overriding content-visibility:hidden`)
    else pass('the content-visibility:hidden panel did not paint')
  }
  // reveal-rehide must be caught by the GRADE, not by the neutraliser.
  if (c.file === 'reveal-rehide.html' && r.neutralised !== 0) {
    fail(`expected the neutraliser to touch nothing here, it touched ${r.neutralised}`)
  }
}

// ---------------------------------------------------------------------------
// GEOMETRY. The paint grade is STRUCTURALLY BLIND to this class, so it needs its
// own assertion: the census runs after the neutralisation and therefore describes
// the MUTATED page, so content the neutraliser MOVED is expected where it now is,
// painted where it now is, and grades clean. Nothing else here would notice.
//
// content-visibility:auto implies layout+style+paint containment; overriding it
// to visible strips all three, and layout containment is what makes the element a
// containing block for absolutely and fixed positioned descendants. Measured
// without the restoration: abs y=300 -> 0, fixed y=300 -> 0, overflow y=860 -> 560.
console.log('\ncontainment.html — the neutraliser must not MOVE anything')
{
  const GEOM = `(() => {
    const g = (s) => { const e = document.querySelector(s); if (!e) return null
      const r = e.getBoundingClientRect(); return Math.round(r.top + scrollY) }
    return { abs: g('.abs'), fixed: g('.fix'), spill: g('.spill'), docH: document.documentElement.scrollHeight }
  })()`
  const measure = async (neutralise) => runGeometry(GEOM, neutralise)
  try {
    const base = await measure(false)
    const after = await measure(true)
    console.log(`    baseline ${JSON.stringify(base)}`)
    console.log(`    shipped  ${JSON.stringify(after)}`)
    for (const k of ['abs', 'fixed', 'spill', 'docH']) {
      if (base[k] !== after[k]) fail(`neutralising MOVED ${k}: ${base[k]} -> ${after[k]} — restore the containment content-visibility:auto implied`)
      else pass(`${k} unchanged at ${base[k]}`)
    }
  } catch (err) { fail(`geometry check threw: ${err.message}`) }
}

console.log(failures === 0 ? '\nall hazard expectations held' : `\n${failures} FAILED`)
process.exit(failures === 0 ? 0 : 1)
