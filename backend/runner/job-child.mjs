// The job half of the lighthouse runner: ONE job per process (PULSE-138).
//
// server.mjs forks this file once per /run, /capture or /pdf, sends it the job,
// and waits for this process to answer and EXIT. Everything that touches Chrome or
// Lighthouse lives here, so their memory belongs to a process that ends with the
// job — see child-job.mjs for the measurement that made this necessary. The code
// below was moved verbatim from server.mjs; its comments still describe it.
//
// Protocol (Node IPC, 'advanced' serialisation):
//   parent → child  { kind: 'run'|'capture'|'pdf'|'verify'|'scan'|'picture', args: [...] }
//   child  → parent { type: 'chrome', pid }   once per launched Chrome (its process group)
//   child  → parent { type: 'result', result } | { type: 'error', message }
// then the child exits.

import { deriveBudget } from './budget.mjs'
import {
  NEUTRALISE_CONTENT_VISIBILITY,
  RENDER_SKIPPED_BY_BAND,
  DOM_INK_BY_BAND,
  gradeExpression,
  paintGap,
} from './capture-page.mjs'
import { PDF_PRINT_OPTIONS, PRINT_READY_TIMEOUT_MS } from './pdf-target.mjs'
import { withTimeout, navigateAndWaitForLoad } from './nav-wait.mjs'
import { VERIFY_INIT_SCRIPT, VERIFY_READ_PAGE, INTERCEPT_PATTERNS, isPulseScriptUrl, readSend, fulfilment } from './verify-page.mjs'
import {
  SCAN_CHROME_FLAGS, SCAN_LIMITS, SCAN_GLOBALS, scanReadPage, scanUserAgent, shouldFail, addRequest, cookieEvidence,
  newEvidence, finishEvidence,
} from './scan-page.mjs'
import { watchMemory, memoryAnswer } from './memory-watch.mjs'
import {
  PICTURE_CHROME_FLAGS, PICTURE_VIEWPORT, PICTURE_WEBP_QUALITY, PICTURE_LIMITS, pictureUserAgent,
} from './picture-page.mjs'
import {
  CONSENT_WORLD, CONSENT_HIDE_SCRIPT, CONSENT_CHECK, CONSENT_CHECK_MS, CAPTURE_CONSENT_SCRIPT, CAPTURE_CONSENT_CHECK,
  readConsentCheck,
} from './consent-hide.mjs'
import { runFlags, hostSpeedCategory, hostSlowdown, assertHostSlowed, HOST_SPEED_AUDIT_ID } from './run-settings.mjs'
import { egressProxyFlags, egressProxyOn, startEgressProxy } from './egress-proxy.mjs'
import BaseGatherer from 'lighthouse/core/gather/base-gatherer.js'
import { Audit } from 'lighthouse/core/audits/audit.js'
import lighthouse from 'lighthouse'
import * as chromeLauncher from 'chrome-launcher'
import desktopConfig from 'lighthouse/core/config/desktop-config.js'

// Same derivation, same environment as the server, so every budget agrees.
const BUDGET = deriveBudget(process.env)
const RUN_TIMEOUT_MS = BUDGET.runTimeoutMs

const log = (level, msg, fields = {}) =>
  console.log(JSON.stringify({ time: new Date().toISOString(), level, msg, ...fields }))

// --- the run ---------------------------------------------------------------

const CHROME_FLAGS = [
  // No user namespaces are available under the cluster's `restricted`
  // PodSecurity standard, so Chrome's own sandbox cannot start. The containment
  // that replaces it is the pod itself: non-root, all capabilities dropped,
  // read-only root filesystem, no service-account token, and an egress
  // NetworkPolicy. See the SSRF note at the top of this file.
  '--no-sandbox',
  '--disable-gpu',
  '--disable-extensions',
  '--disable-background-networking',
  '--no-first-run',
  '--no-default-browser-check',
  // /dev/shm is an in-pod tmpfs emptyDir (512Mi). Without it the container
  // default is 64Mi and Chrome dies mid-render with a tab crash that surfaces
  // as an unhelpful protocol timeout.
]

const CATEGORIES = ['performance', 'accessibility', 'best-practices', 'seo']

// How long a navigation's load event is given before it is tolerated as never
// firing — see navigateAndWaitForLoad in nav-wait.mjs and its callers below.
const LOAD_EVENT_TIMEOUT_MS = 30_000

// The timeout lives INSIDE this function, above the finally, so a timed-out run
// still kills its Chrome before the returned promise settles. Racing the
// timeout OUTSIDE — around the serialised call — would release the mutex while
// the wedged Chrome was still burning the CPU, and the next run would then be
// measured against that contention. That is the precise failure this whole
// service is arranged to prevent, so the ordering here is load-bearing.
// Shared Chrome lifecycle for /run and /capture — the launch/orphan-reaping
// discipline below is identical for both, and drift between two copies is
// exactly how the original leak came back.
// The Community Edition's egress control (egress-proxy.mjs, review F2): with RUNNER_EGRESS_PROXY=on, one proxy per job
// process on loopback, started before the first Chrome, and every Chrome of the job sends its requests through it.
// Without the setting (Cloud, whose NetworkPolicy holds) Chrome gets no proxy flags at all.
// The proxy itself is kept, not only its port: the picture asks it where it connected (runPicture).
let egressProxy = null
async function egressFlags() {
  if (!egressProxyOn()) return []
  if (!egressProxy) egressProxy = startEgressProxy({ log })
  return egressProxyFlags((await egressProxy).port)
}

async function launchChrome(extraFlags = []) {
  const proxyFlags = await egressFlags()
  try {
    const chrome = await withTimeout(
      chromeLauncher.launch({
        chromeFlags: [...CHROME_FLAGS, ...extraFlags, ...proxyFlags],
        chromePath: process.env.CHROME_PATH || undefined,
      }),
      BUDGET.launchTimeoutMs,
      'chrome launch',
    )
    // Tell the supervisor which process group this browser leads, so that if THIS
    // process dies before its finally runs (OOM, crash, deadline), the server can
    // still kill the browser. See child-job.mjs.
    if (process.send && Number.isInteger(chrome.pid)) process.send({ type: 'chrome', pid: chrome.pid })
    return chrome
  } catch (err) {
    // 🔴 A FAILED LAUNCH STILL SPAWNED A BROWSER. chrome-launcher only returns
    // the kill handle on success, so both failure paths leak a live Chrome:
    // when our 30s race loses, the abandoned launch() later resolves a handle
    // nobody holds; and when chrome-launcher's own waitUntilReady() exhausts its
    // retries, the process it spawned is never reaped either.
    //
    // An orphan is not merely a leak here — it burns CPU inside the same cgroup
    // as the NEXT run, which inflates TBT and Time to Interactive by a
    // plausible-looking amount and gets stored as a median-of-3 check with full
    // provenance. That is exactly the contamination this file's property #1
    // exists to prevent. killAll() is the one API that reaches an instance whose
    // launch rejected.
    try {
      await chromeLauncher.killAll()
    } catch (killErr) {
      log('warn', 'killAll after failed launch failed', { error: String(killErr) })
    }
    throw err
  }
}

// On mobile the page loads as slowly as on PageSpeed's machines (run-settings.mjs, item 2): Chrome slows the page's
// CPU for the real load only, from just before navigation (after Lighthouse's own throttling reset) to just after it, so
// the accessibility, screenshot and other gatherers that run after the load are not slowed. The rate is this host's
// own: Lighthouse benchmarks the machine before the load (baseArtifacts.BenchmarkIndex), and hostSlowdown turns that
// into the slowdown that brings it to PageSpeed's speed. Lighthouse gathers an artifact only when an audit needs it,
// hence the unscored HostSpeedAudit, kept in performance at weight 0; it records the rate and the benchmark in the
// report, and runLighthouse refuses a mobile report without them (assertHostSlowed).
class HostSpeed extends BaseGatherer {
  meta = { supportedModes: ['navigation'] }
  /** @type {{rate: number, benchmark: number} | null} */
  applied = null
  async startSensitiveInstrumentation(context) {
    const benchmark = context.baseArtifacts.BenchmarkIndex
    const rate = hostSlowdown(benchmark)
    await context.driver.defaultSession.sendCommand('Emulation.setCPUThrottlingRate', { rate })
    this.applied = { rate, benchmark: Math.round(benchmark) }
  }
  async stopSensitiveInstrumentation(context) {
    await context.driver.defaultSession.sendCommand('Emulation.setCPUThrottlingRate', { rate: 1 })
  }
  async getArtifact() {
    if (!this.applied) throw new Error('the page load was not slowed')
    return this.applied
  }
}
class HostSpeedAudit extends Audit {
  static get meta() {
    return {
      id: HOST_SPEED_AUDIT_ID,
      title: 'Page loaded at PageSpeed host speed',
      description: "Pulse's runner slows the page's CPU during the load to the speed of PageSpeed's machines.",
      requiredArtifacts: ['HostSpeed'],
      scoreDisplayMode: Audit.SCORING_MODES.INFORMATIVE,
    }
  }
  static audit(artifacts) {
    const { rate, benchmark } = artifacts.HostSpeed
    return { score: null, displayValue: `${rate}x`, details: { type: 'debugdata', rate, benchmark } }
  }
}

/**
 * Lighthouse's own config for the strategy: desktop is the shipped desktop preset, unchanged; mobile is the default
 * config plus the HostSpeed gatherer and the audit that keeps it.
 */
function runConfig(strategy) {
  if (strategy === 'desktop') return desktopConfig
  return {
    extends: 'lighthouse:default',
    artifacts: [{ id: 'HostSpeed', gatherer: { implementation: HostSpeed } }],
    audits: [{ implementation: HostSpeedAudit }],
    categories: hostSpeedCategory(),
  }
}

async function runLighthouse(url, strategy) {
  const chrome = await launchChrome()
  try {
    // Mobile is Lighthouse's DEFAULT config (Moto G Power, simulated Slow 4G), as
    // PSI's strategy=mobile, and desktop the shipped desktop preset, as PSI's
    // strategy=desktop. Neither is hand-rolled: the only overrides are the measured
    // settings in run-settings.mjs (Shopify's pixel manager left out, the page
    // loaded at PageSpeed's host speed, the simulated mobile CPU slowdown), and
    // changing them reprices every stored history against the new rows.
    const flags = runFlags(strategy, chrome.port, CATEGORIES)
    const config = runConfig(strategy)
    const result = await withTimeout(lighthouse(url, flags, config), RUN_TIMEOUT_MS, 'lighthouse run')
    if (!result || !result.lhr) throw new Error('lighthouse returned no result')
    assertHostSlowed(result.lhr, strategy)
    return result.lhr
  } finally {
    // kill() is best-effort: if Chrome already died, the run has failed anyway
    // and an exception here would mask the real cause.
    try {
      await chrome.kill()
    } catch (err) {
      log('warn', 'chrome kill failed', { error: String(err) })
    }
  }
}

// --- capture (CDP, deliberately NOT Lighthouse) -----------------------------
//
// Lighthouse's full-page screenshot RESIZES the emulated viewport to the
// document height. Any section sized in viewport units re-resolves against
// that giant viewport — a 100vh hero balloons to the whole capture and pushes
// the rest of the page out of frame (measured on one site,
// 19-08-2026) — and lazily-loaded content below the fold never loads because
// nothing ever scrolls. The capture path drives Chrome directly instead:
// normal viewport, a pre-scroll pass to trigger lazy loading, then
// Page.captureScreenshot with captureBeyondViewport, which renders past the
// viewport WITHOUT reflowing layout.
//
// 🔴 THE PRE-SCROLL IS NOT ENOUGH, AND THAT IS STRUCTURAL (04-09-2026).
// captureBeyondViewport renders past the viewport; it does NOT enlarge the
// LAYOUT viewport. So anything Chrome declines to render because it sits far
// from the viewport is still unrendered at capture time, and scrolling back to
// the top UN-RENDERS whatever the pre-scroll just triggered. `content-visibility:
// auto` is exactly that: Chrome skips the contents, `contain-intrinsic-size`
// keeps the box, and the capture comes back the right HEIGHT with a HOLE in it.
// Measured on one site: ten <section> elements, one continuous blank
// run of 5,738px = 66% of the image, stored status='ok' and rendered to the
// customer as four grey sheets on their own dashboard.
//
// That was the THIRD way this one feature has silently produced a wrong picture
// (19-08 Lighthouse viewport ballooning, 20-08 the performance-check donation,
// 04-09 content-visibility). Two mechanisms were fixed and the third still got
// through, so the capture no longer only renders — it GRADES itself, and the
// grade is what covers the fourth one nobody has met yet. See capture-page.mjs.
//
// Cookie-consent dialogs of well-known platforms are kept out of the capture
// (10-12-2026) with the site picture's own step (consent-hide.mjs, checkConsent):
// the daily picture shows the site, not a banner over it.
//
// Viewports match Lighthouse's device presets so capture imagery and audit
// imagery stay comparable.
const CAPTURE_VIEWPORTS = {
  desktop: { width: 1350, height: 940, deviceScaleFactor: 1, mobile: false },
  mobile: { width: 412, height: 823, deviceScaleFactor: 1.75, mobile: true },
}
// Bounds the artifact for pathological pages; the scroll-depth card renders
// quarters, so beyond this the crop detail is invisible anyway.
const CAPTURE_MAX_HEIGHT = 16000
const CAPTURE_WEBP_QUALITY = 82

const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms))

// Minimal CDP client over the DevTools websocket. Node 22's global WebSocket
// and fetch make this dependency-free; a wire error rejects every in-flight
// command so a dying Chrome cannot strand the capture mid-await.
function connectCdp(wsUrl) {
  return new Promise((resolve, reject) => {
    const ws = new WebSocket(wsUrl)
    let nextId = 1
    const pending = new Map()
    const eventWaiters = new Map()
    // waitForEvent is one-shot. Some events (a redirect chain's responses) arrive
    // repeatedly and we want every one, so subscribers are separate from waiters.
    const eventSubs = new Map()
    const failAll = (err) => {
      for (const { rej } of pending.values()) rej(err)
      pending.clear()
    }
    ws.addEventListener('open', () => resolve(api))
    ws.addEventListener('error', () => {
      const err = new Error('cdp websocket error')
      failAll(err)
      reject(err)
    })
    ws.addEventListener('close', () => failAll(new Error('cdp websocket closed')))
    ws.addEventListener('message', (ev) => {
      const msg = JSON.parse(ev.data)
      if (msg.id && pending.has(msg.id)) {
        const { res, rej } = pending.get(msg.id)
        pending.delete(msg.id)
        if (msg.error) rej(new Error(`cdp ${msg.error.message}`))
        else res(msg.result)
      } else if (msg.method) {
        if (eventWaiters.has(msg.method)) {
          const notify = eventWaiters.get(msg.method)
          eventWaiters.delete(msg.method)
          notify(msg.params)
        }
        const sub = eventSubs.get(msg.method)
        // A throwing subscriber must not take down the message pump — it would
        // strand every in-flight command on a wire that is otherwise healthy.
        if (sub) { try { sub(msg.params) } catch { /* diagnostic only */ } }
      }
    })
    const api = {
      send: (method, params = {}) =>
        new Promise((res, rej) => {
          const id = nextId++
          pending.set(id, { res, rej })
          ws.send(JSON.stringify({ id, method, params }))
        }),
      waitForEvent: (method, ms) =>
        withTimeout(new Promise((res) => eventWaiters.set(method, res)), ms, `cdp event ${method}`),
      onEvent: (method, fn) => { eventSubs.set(method, fn) },
      close: () => {
        try { ws.close() } catch { /* already gone */ }
      },
    }
  })
}

// evalValue runs an expression in the page and returns its value, falling back
// rather than failing the capture. Grading is a DIAGNOSTIC: a page that refuses
// to be measured should still yield its picture, marked ungraded — throwing away
// a good render because the grader tripped would be the cure causing the disease.
async function evalValue(cdp, expression, fallback) {
  try {
    const r = await cdp.send('Runtime.evaluate', { expression, returnByValue: true, awaitPromise: true })
    if (r?.exceptionDetails) return fallback
    return r?.result?.value ?? fallback
  } catch {
    return fallback
  }
}

// Consent dialogs (consent-hide.mjs), in the picture (runPicture) and the capture (runCdpCapture): the hiding script
// runs at the start of every document in CONSENT_WORLD, and checkConsent runs its check in that same world right
// before the page is drawn. Page.createIsolatedWorld with the script's world name answers the world the script already
// made in the current document. Like evalValue, a check that cannot answer gives null and never fails the job. The
// capture passes its own check: its style also releases scroll locks, and it names the ones it released.
async function checkConsent(cdp, frameId, expression = CONSENT_CHECK) {
  try {
    return await withTimeout((async () => {
      const world = await cdp.send('Page.createIsolatedWorld', { frameId, worldName: CONSENT_WORLD })
      const r = await cdp.send('Runtime.evaluate', {
        expression, contextId: world.executionContextId, returnByValue: true,
      })
      return readConsentCheck(r?.result?.value)
    })(), CONSENT_CHECK_MS, 'consent check')
  } catch {
    return null
  }
}

// gradeCapture decodes the capture we just took and compares what painted
// against what the DOM said was there.
//
// 🔴 It navigates to about:blank FIRST, and that is not tidiness. The customer's
// page may carry a Content-Security-Policy whose img-src forbids data: URLs, in
// which case decoding the screenshot inside that page fails — on precisely the
// security-conscious sites whose captures we most want graded. about:blank
// carries no policy of its own.
async function gradeCapture(cdp, base64, census, renderSkipped, deviceScaleFactor = 1) {
  const startedAt = Date.now()
  // Chrome's own verdict travels with the grade even if the pixel half fails —
  // it is measured on the live page and is exact, so losing it to a decode
  // problem would throw away the better of the two signals.
  const skipped = renderSkipped && renderSkipped.ok === true
    ? {
        renderSkippedElements: renderSkipped.elements,
        renderSkippedBands: renderSkipped.bands,
        renderSkipPartial: renderSkipped.partial === true,
      }
    : {}
  // 🔴 A CENSUS THAT DID NOT RUN IS NOT AN EMPTY PAGE. Without this the caller's
  // fallback made a failed census indistinguishable from "no content here", and
  // the capture was accepted as graded-and-clean.
  if (!census || census.ok !== true) {
    return { graded: false, reason: 'dom census did not run', ...skipped }
  }
  try {
    await cdp.send('Page.navigate', { url: 'about:blank' })
    await sleep(200)
    const pixelBands = await evalValue(cdp, gradeExpression(`data:image/webp;base64,${base64}`, undefined, deviceScaleFactor), null)
    if (!Array.isArray(pixelBands) || pixelBands.length === 0) {
      return { graded: false, reason: 'grade produced no bands', ...skipped }
    }
    return {
      graded: true,
      gradeMs: Date.now() - startedAt,
      // A page whose content lives in an iframe is known-unmeasured, not clean.
      frames: census.frames,
      hiddenInk: census.hiddenInk,
      ...paintGap(census.bands, pixelBands),
      ...skipped,
    }
  } catch (err) {
    return { graded: false, reason: String(err && err.message ? err.message : err), ...skipped }
  }
}

async function runCdpCapture(url, strategy) {
  const chrome = await launchChrome()
  let cdp
  try {
    return await withTimeout((async () => {
      const list = await (await fetch(`http://127.0.0.1:${chrome.port}/json/list`)).json()
      const target = list.find((t) => t.type === 'page')
      if (!target) throw new Error('capture: chrome exposed no page target')
      cdp = await connectCdp(target.webSocketDebuggerUrl)

      await cdp.send('Page.enable')
      // The main-frame response status was being thrown away. A 404, a 410, or a
      // bot wall that answers 403 renders a perfectly good-looking page, grades
      // CLEAN (it is ink-rich — it is a real page, just not the customer's), and
      // becomes their dashboard imagery. Keeping the status is the cheapest
      // possible cover for that whole class.
      await cdp.send('Network.enable')
      let navStatus = 0
      let navFrameId = null
      cdp.onEvent('Network.responseReceived', (p) => {
        // Document-type response on the frame we navigated: the main document.
        if (p.type === 'Document' && (navFrameId === null || p.frameId === navFrameId)) {
          if (navFrameId === null) navFrameId = p.frameId
          navStatus = p.response?.status ?? 0
        }
      })
      const vp = CAPTURE_VIEWPORTS[strategy] ?? CAPTURE_VIEWPORTS.desktop
      await cdp.send('Emulation.setDeviceMetricsOverride', vp)
      if (vp.mobile) await cdp.send('Emulation.setTouchEmulationEnabled', { enabled: true })
      // The dialogs of well-known consent platforms are kept out of the capture from each document's start, as they
      // are out of the picture: a style in a world of the job's own, never a click (consent-hide.mjs). The style
      // matches a dialog whenever it comes, so one that a scroll brings or brings back stays hidden through the
      // pre-scroll and the full-height screenshot, and the style is put back whenever the page drops it. The capture's
      // style also releases the scroll lock a found platform put on the page (CONSENT_SCROLL_LOCKS), from the same
      // start, so the pre-scroll reaches the whole page and the screenshot draws it.
      await cdp.send('Page.addScriptToEvaluateOnNewDocument', { source: CAPTURE_CONSENT_SCRIPT, worldName: CONSENT_WORLD })

      // Navigate; a page whose load event is held open by a slow third party
      // still gets captured — whatever rendered is the honest state. See
      // nav-wait.mjs for why the waiter's rejection is handled from the
      // moment it is armed, not after this call returns.
      await navigateAndWaitForLoad(cdp, url, {
        loadEventTimeoutMs: LOAD_EVENT_TIMEOUT_MS,
        errorPrefix: 'capture',
        onNavigated: (nav) => { if (nav?.frameId) navFrameId = nav.frameId },
      })
      await sleep(1500)

      // Undo content-visibility BEFORE the pre-scroll, so the scroll pass sees
      // the real layout and lazy triggers fire against real positions.
      const neutralisedBefore = await evalValue(cdp, NEUTRALISE_CONTENT_VISIBILITY, null)

      // Pre-scroll viewport by viewport so IntersectionObserver-gated content
      // actually loads, then return to the top and let it settle.
      const first = await cdp.send('Page.getLayoutMetrics')
      const measured = Math.ceil(first.cssContentSize?.height ?? first.contentSize?.height ?? vp.height)
      for (let y = vp.height; y < Math.min(measured, CAPTURE_MAX_HEIGHT); y += vp.height) {
        await cdp.send('Runtime.evaluate', { expression: `window.scrollTo(0, ${y})` })
        await sleep(300)
      }
      await cdp.send('Runtime.evaluate', { expression: 'window.scrollTo(0, 0)' })
      await sleep(1200)

      // Again: the pre-scroll can mount sections that carry their own
      // content-visibility, and those were not in the DOM the first time.
      const neutralisedAfter = await evalValue(cdp, NEUTRALISE_CONTENT_VISIBILITY, null)
      if (neutralisedAfter > 0) await sleep(400)

      // After the pre-scroll, before the page is measured and drawn: the consent style put back if the page removed
      // it, and which platforms' dialogs it keeps out, so the height, the census and the screenshot below all see the
      // page without them. A check that cannot answer leaves the capture as it is (null).
      const consent = await checkConsent(cdp, navFrameId, CAPTURE_CONSENT_CHECK)

      // Lazy content can grow the document — measure again before capturing.
      const second = await cdp.send('Page.getLayoutMetrics')
      const fullHeight = Math.ceil(second.cssContentSize?.height ?? measured)
      const height = Math.max(vp.height, Math.min(fullHeight, CAPTURE_MAX_HEIGHT))

      // Ask the PAGE what should be on it, while the page is still loaded.
      // null (not {}) when the census could not run — see DOM_INK_BY_BAND.
      const census = await evalValue(cdp, DOM_INK_BY_BAND, null)
      // Chrome's own content-visibility answer. Recorded for triage; NOT a gate.
      const renderSkipped = await evalValue(cdp, RENDER_SKIPPED_BY_BAND, null)
      const finalUrl = await evalValue(cdp, 'document.location.href', '')

      const shot = await cdp.send('Page.captureScreenshot', {
        format: 'webp',
        quality: CAPTURE_WEBP_QUALITY,
        captureBeyondViewport: true,
        clip: { x: 0, y: 0, width: vp.width, height, scale: 1 },
      })
      if (!shot || !shot.data) throw new Error('capture: chrome returned no screenshot data')

      const quality = await gradeCapture(cdp, shot.data, census, renderSkipped, vp.deviceScaleFactor)
      quality.httpStatus = navStatus
      quality.finalUrl = finalUrl

      return {
        data: `data:image/webp;base64,${shot.data}`,
        width: vp.width,
        height,
        // null, not 0: "the neutraliser threw" and "there was nothing to
        // neutralise" are different facts and must not share a value.
        neutralised: neutralisedBefore === null || neutralisedAfter === null
          ? null
          : neutralisedBefore + neutralisedAfter,
        quality,
        // For server.mjs's log line only: platform names from the fixed list, and counts.
        consent,
      }
    })(), RUN_TIMEOUT_MS, 'capture')
  } finally {
    if (cdp) cdp.close()
    try {
      await chrome.kill()
    } catch (err) {
      log('warn', 'chrome kill failed', { error: String(err) })
    }
  }
}

// --- pdf (CDP Page.printToPDF, PULSE-133) -----------------------------------
//
// Prints a Pulse growth report's print page (/r/<token>/print) to 16:9 landscape pages. The page
// renders the frozen report from one API read; it marks <html data-print-ready="true"> when the
// slides are drawn and data-print-error when it could not load, and this waits for one or the
// other. A main document that is not a 200 fails the print: an error page must never become the
// report's cached PDF.
//
// 🔴 The URL carries the report's token and a print key. It is never logged — only its host.
async function runCdpPdf(url) {
  const chrome = await launchChrome()
  let cdp
  try {
    return await withTimeout((async () => {
      const list = await (await fetch(`http://127.0.0.1:${chrome.port}/json/list`)).json()
      const target = list.find((t) => t.type === 'page')
      if (!target) throw new Error('pdf: chrome exposed no page target')
      cdp = await connectCdp(target.webSocketDebuggerUrl)

      await cdp.send('Page.enable')
      await cdp.send('Network.enable')
      let navStatus = 0
      let navFrameId = null
      cdp.onEvent('Network.responseReceived', (p) => {
        if (p.type === 'Document' && (navFrameId === null || p.frameId === navFrameId)) {
          if (navFrameId === null) navFrameId = p.frameId
          navStatus = p.response?.status ?? 0
        }
      })
      // The slide's own size, so layout matches the page it prints onto.
      await cdp.send('Emulation.setDeviceMetricsOverride', { width: 1280, height: 720, deviceScaleFactor: 1, mobile: false })

      // See nav-wait.mjs for why the waiter's rejection is handled from the
      // moment it is armed, not after this call returns.
      await navigateAndWaitForLoad(cdp, url, {
        loadEventTimeoutMs: LOAD_EVENT_TIMEOUT_MS,
        errorPrefix: 'pdf',
        onNavigated: (nav) => { if (nav?.frameId) navFrameId = nav.frameId },
      })
      if (navStatus !== 200) throw new Error(`pdf: print page answered ${navStatus}`)

      // Wait for the page to say it is drawn (or failed), then for its fonts.
      const deadline = Date.now() + PRINT_READY_TIMEOUT_MS
      let state = null
      while (Date.now() < deadline) {
        state = await evalValue(cdp,
          "document.documentElement.dataset.printError ? 'error' : (document.documentElement.dataset.printReady === 'true' ? 'ready' : null)",
          null)
        if (state) break
        await sleep(200)
      }
      if (state === 'error') throw new Error('pdf: the print page could not load the report')
      await evalValue(cdp, 'document.fonts ? document.fonts.ready.then(() => true) : true', true)

      const printed = await cdp.send('Page.printToPDF', { ...PDF_PRINT_OPTIONS })
      if (!printed || !printed.data) throw new Error('pdf: chrome returned no PDF data')
      return { data: Buffer.from(printed.data, 'base64'), ready: state === 'ready' }
    })(), RUN_TIMEOUT_MS, 'pdf')
  } finally {
    if (cdp) cdp.close()
    try {
      await chrome.kill()
    } catch (err) {
      log('warn', 'chrome kill failed', { error: String(err) })
    }
  }
}

// --- the install check (/verify, 16-11-2026) --------------------------------
//
// Opens the homepage the way a visitor's browser would and records what happened: the page's
// answer, the Pulse tag, the script request, and the visit the script sends. The visit is ANSWERED
// HERE (Fetch.fulfillRequest), so it never reaches ingest and nothing is counted. Evidence only:
// pulse-backend turns it into the steps the customer reads (internal/installcheck).
const VERIFY_BUDGET_MS = 45_000
// After the load event, how long the tracker gets to send its pageview. It is a deferred script
// that sends at once, so a few seconds is plenty; a site that injects it late (a tag manager) gets
// the rest of this window.
const VERIFY_SEND_WAIT_MS = 10_000

async function runVerify(url) {
  const chrome = await launchChrome()
  let cdp
  const startedAt = Date.now()
  const evidence = {
    page: { status: 0, ms: null, error: null },
    scripts: [],
    sends: [],
    read: null,
  }
  try {
    return await withTimeout((async () => {
      const list = await (await fetch(`http://127.0.0.1:${chrome.port}/json/list`)).json()
      const target = list.find((t) => t.type === 'page')
      if (!target) throw new Error('verify: chrome exposed no page target')
      cdp = await connectCdp(target.webSocketDebuggerUrl)

      await cdp.send('Page.enable')
      await cdp.send('Network.enable')
      await cdp.send('Page.addScriptToEvaluateOnNewDocument', { source: VERIFY_INIT_SCRIPT })
      await cdp.send('Emulation.setDeviceMetricsOverride', CAPTURE_VIEWPORTS.desktop)
      await cdp.send('Fetch.enable', { patterns: INTERCEPT_PATTERNS })

      let navFrameId = null
      const requests = new Map() // requestId -> script entry
      let tagSrcs = []
      cdp.onEvent('Network.requestWillBeSent', (p) => {
        if (isPulseScriptUrl(p.request?.url, tagSrcs) && !requests.has(p.requestId) && evidence.scripts.length < 5) {
          const entry = { url: String(p.request.url).slice(0, 300), status: 0, blockedReason: null, error: null }
          requests.set(p.requestId, entry)
          evidence.scripts.push(entry)
        }
      })
      cdp.onEvent('Network.responseReceived', (p) => {
        if (p.type === 'Document' && (navFrameId === null || p.frameId === navFrameId)) {
          if (navFrameId === null) navFrameId = p.frameId
          evidence.page.status = p.response?.status ?? 0
          evidence.page.ms = Date.now() - startedAt
        }
        const entry = requests.get(p.requestId)
        if (entry) entry.status = p.response?.status ?? 0
      })
      cdp.onEvent('Network.loadingFailed', (p) => {
        const entry = requests.get(p.requestId)
        if (entry) {
          entry.blockedReason = p.blockedReason || null
          entry.error = p.errorText ? String(p.errorText).slice(0, 200) : null
        }
      })
      let sentResolve
      const sent = new Promise((r) => { sentResolve = r })
      cdp.onEvent('Fetch.requestPaused', (p) => {
        const method = p.request?.method || 'GET'
        const send = readSend(p.request?.url || '', method, p.request?.postData)
        if (evidence.sends.length < 10) evidence.sends.push(send)
        if (send.pageview) sentResolve()
        cdp.send('Fetch.fulfillRequest', { requestId: p.requestId, ...fulfilment(method) }).catch(() => {})
      })

      try {
        await navigateAndWaitForLoad(cdp, url, {
          loadEventTimeoutMs: 20_000,
          errorPrefix: 'verify',
          onNavigated: (nav) => { if (nav?.frameId) navFrameId = nav.frameId },
        })
      } catch (err) {
        evidence.page.error = String(err && err.message ? err.message : err).replace(/^verify: navigation failed: /, '').slice(0, 200)
        return evidence
      }
      // Tags the page already holds, so a script served from the site's own address is recognised.
      const early = await evalValue(cdp, VERIFY_READ_PAGE, null)
      if (early) tagSrcs = early.tags.map((t) => t.src).filter(Boolean)
      await Promise.race([sent, sleep(VERIFY_SEND_WAIT_MS)])
      await sleep(500)
      evidence.read = await evalValue(cdp, VERIFY_READ_PAGE, null)
      return evidence
    })(), VERIFY_BUDGET_MS, 'verify')
  } finally {
    if (cdp) cdp.close()
    try {
      await chrome.kill()
    } catch (err) {
      log('warn', 'chrome kill failed', { error: String(err) })
    }
  }
}

// --- the site scan (/scan, 18-11-2026) -----------------------------------------
//
// The cookie and tracker scanner and the analytics detector (pulse.ciphera.net/tools): a stranger's
// homepage, opened once as a first visit with no clicks, in a Chrome hardened for pages nobody
// vetted (SCAN_CHROME_FLAGS). Evidence only, never a value: see scan-page.mjs. pulse-backend
// classifies it (internal/sitescan). Design: an internal note
async function runScan(url, globals = SCAN_GLOBALS) {
  const chrome = await launchChrome(SCAN_CHROME_FLAGS)
  let cdp
  const startedAt = Date.now()
  const evidence = newEvidence()
  // The memory line (review §10, S1): past it this scan's Chrome is killed, before the page can take
  // the whole container (this process's server included) past its limit, and the scan answers at
  // once with what it read so far. The kill alone does not end the flow below: commands sent after
  // Chrome's socket closed, and the load-event wait, are not rejected by the close, so the flow would
  // run to its 30 s budget (measured on production, 18-11-2026). `atLine` settles the race instead.
  let reachLine
  const atLine = new Promise((resolve) => { reachLine = resolve })
  const memory = watchMemory((ceiling, current) => {
    log('warn', 'scan stopped at the memory line', {
      ceiling_mib: Math.round(ceiling / 1048576),
      current_mib: current === null ? null : Math.round(current / 1048576),
    })
    try {
      chrome.kill() // SIGKILL to Chrome's whole process group, then its profile is deleted
    } catch (err) {
      log('warn', 'chrome kill at the memory line failed', { error: String(err) })
    }
    reachLine()
  })
  try {
    const flow = withTimeout((async () => {
      // Every wait below ends before the budget does, so a slow page still yields its evidence.
      const hardStop = Date.now() + SCAN_LIMITS.budgetMs - 2_500
      const version = await (await fetch(`http://127.0.0.1:${chrome.port}/json/version`)).json()
      evidence.userAgent = scanUserAgent(version['User-Agent'])
      const list = await (await fetch(`http://127.0.0.1:${chrome.port}/json/list`)).json()
      const target = list.find((t) => t.type === 'page')
      if (!target) throw new Error('scan: chrome exposed no page target')
      cdp = await connectCdp(target.webSocketDebuggerUrl)

      await cdp.send('Page.enable')
      await cdp.send('Network.enable')
      await cdp.send('Network.setUserAgentOverride', { userAgent: evidence.userAgent })
      await cdp.send('Emulation.setDeviceMetricsOverride', CAPTURE_VIEWPORTS.desktop)
      await cdp.send('Fetch.enable', { patterns: [{ urlPattern: '*', requestStage: 'Request' }] })

      // Every request the page makes passes here first: recorded (host and path only), then let
      // through, or refused when it is media or a font.
      let lastActivity = Date.now()
      cdp.onEvent('Fetch.requestPaused', (p) => {
        lastActivity = Date.now()
        addRequest(evidence, p.request?.url || '', p.resourceType)
        const next = shouldFail(p.resourceType)
          ? cdp.send('Fetch.failRequest', { requestId: p.requestId, errorReason: 'BlockedByClient' })
          : cdp.send('Fetch.continueRequest', { requestId: p.requestId })
        next.catch(() => {})
      })
      let navFrameId = null
      cdp.onEvent('Network.responseReceived', (p) => {
        lastActivity = Date.now()
        if (p.type === 'Document' && (navFrameId === null || p.frameId === navFrameId)) {
          if (navFrameId === null) navFrameId = p.frameId
          evidence.page.status = p.response?.status ?? 0
          evidence.page.ms = Date.now() - startedAt
        }
      })
      cdp.onEvent('Network.loadingFinished', () => { lastActivity = Date.now() })
      cdp.onEvent('Network.loadingFailed', () => { lastActivity = Date.now() })

      try {
        await navigateAndWaitForLoad(cdp, url, {
          loadEventTimeoutMs: SCAN_LIMITS.loadEventMs,
          errorPrefix: 'scan',
          onNavigated: (nav) => { if (nav?.frameId) navFrameId = nav.frameId },
        })
      } catch (err) {
        evidence.page.error = String(err && err.message ? err.message : err).replace(/^scan: navigation failed: /, '').slice(0, 200)
        return finishEvidence(evidence)
      }

      // Then until the page has been quiet for a second, at most quietMaxMs more: trackers that a
      // tag manager or a consent tool loads arrive after the load event.
      const quietDeadline = Math.min(Date.now() + SCAN_LIMITS.quietMaxMs, hardStop)
      while (Date.now() < quietDeadline && Date.now() - lastActivity < SCAN_LIMITS.quietMs) {
        await sleep(200)
      }

      const read = await evalValue(cdp, scanReadPage(globals), null)
      if (read) {
        evidence.page.finalUrl = typeof read.finalUrl === 'string' ? read.finalUrl : null
        evidence.globals = read.globals && typeof read.globals === 'object' ? read.globals : {}
      }
      // Every cookie in this fresh profile: the site's own and every other company's.
      // Network.getAllCookies is the older name of the same read, kept as the fallback.
      let raw = []
      try {
        raw = (await cdp.send('Storage.getCookies')).cookies || []
      } catch {
        raw = (await cdp.send('Network.getAllCookies')).cookies || []
      }
      Object.assign(evidence, cookieEvidence(raw))
      return finishEvidence(evidence)
    })(), SCAN_LIMITS.budgetMs, 'scan')
    // When the line settles the race, the flow is abandoned: its later end is of no interest.
    flow.catch(() => {})
    const out = await Promise.race([flow, atLine.then(() => null)])
    // Past the line, whichever settled first: what was read so far is the answer, not a failed run
    // (and a navigation the kill cut records Chrome's own error, while the line is the cause).
    if (out === null || memory.tripped()) return memoryAnswer(evidence)
    return out
  } catch (err) {
    if (memory.tripped()) return memoryAnswer(evidence)
    throw err
  } finally {
    memory.stop()
    if (cdp) cdp.close()
    // Also after the memory line's kill: chrome-launcher's kill() catches its own errors and
    // deletes the profile each time, so a second call is harmless.
    try {
      await chrome.kill()
    } catch (err) {
      log('warn', 'chrome kill failed', { error: String(err) })
    }
  }
}

// --- the site picture (/picture, 05-12-2026) ---------------------------------
//
// The first screen of a home page somebody looked up before it is a site in Pulse (the add-site screen and the
// sign-up page): a stranger's address, opened once as a first visit with no clicks, in a Chrome hardened as the
// scan's is (PICTURE_CHROME_FLAGS), and drawn as one WebP of the window. No scroll, no full page: the screens
// show the first screen only. The main document's status goes back with the picture and pulse-backend decides
// (internal/sitepicture). Design: an internal note
// 🔴 The address is never logged, and no error message carries it (Chrome's errorText names no URL).
// Consent dialogs are kept out of it as they are out of the capture (checkConsent, with the CDP helpers above).
async function runPicture(url) {
  const chrome = await launchChrome(PICTURE_CHROME_FLAGS)
  let cdp
  // The scan's memory line (memory-watch.mjs): past it this picture's Chrome is killed before the page can take
  // the container (this process's server included) past its limit, and `atLine` ends the flow at once.
  let reachLine
  const atLine = new Promise((resolve) => { reachLine = resolve })
  const memory = watchMemory((ceiling, current) => {
    log('warn', 'picture stopped at the memory line', {
      ceiling_mib: Math.round(ceiling / 1048576),
      current_mib: current === null ? null : Math.round(current / 1048576),
    })
    try {
      chrome.kill()
    } catch (err) {
      log('warn', 'chrome kill at the memory line failed', { error: String(err) })
    }
    reachLine()
  })
  try {
    const flow = withTimeout((async () => {
      const version = await (await fetch(`http://127.0.0.1:${chrome.port}/json/version`)).json()
      const userAgent = pictureUserAgent(version['User-Agent'])
      const list = await (await fetch(`http://127.0.0.1:${chrome.port}/json/list`)).json()
      const target = list.find((t) => t.type === 'page')
      if (!target) throw new Error('picture: chrome exposed no page target')
      cdp = await connectCdp(target.webSocketDebuggerUrl)

      await cdp.send('Page.enable')
      await cdp.send('Network.enable')
      await cdp.send('Network.setUserAgentOverride', { userAgent })
      await cdp.send('Emulation.setDeviceMetricsOverride', PICTURE_VIEWPORT)
      // The dialogs of well-known consent platforms are kept out of the picture from each document's start: a style in
      // a world of the job's own, never a click (consent-hide.mjs).
      await cdp.send('Page.addScriptToEvaluateOnNewDocument', { source: CONSENT_HIDE_SCRIPT, worldName: CONSENT_WORLD })

      // What each document of the main frame answered, by its loader. The picture carries the status and address of
      // the very document drawn, whatever came before it (a redirect, a script's navigation): a bot wall, a 404 or an
      // error page draws a good-looking page that is not the person's site, so pulse-backend keeps only a 2xx (the
      // capture's lesson, runCdpCapture above), and server.mjs keeps only a page on a public address
      // (finalPageProblem in picture-page.mjs).
      const mainFrameId = (await cdp.send('Page.getFrameTree')).frameTree.frame.id
      const documents = new Map()
      // With the egress proxy on, also the port Chrome took each document from (see the end of this flow).
      const ports = new Map()
      cdp.onEvent('Network.responseReceived', (p) => {
        if (p.type === 'Document' && p.frameId === mainFrameId) {
          documents.set(p.loaderId, { status: p.response?.status ?? 0, remoteIP: p.response?.remoteIPAddress ?? '' })
          if (egressProxy) ports.set(p.loaderId, p.response?.remotePort ?? 0)
        }
      })

      // A page whose load event is held open by a slow third party is drawn as it stands.
      await navigateAndWaitForLoad(cdp, url, {
        loadEventTimeoutMs: PICTURE_LIMITS.loadEventMs,
        errorPrefix: 'picture',
      })
      await sleep(PICTURE_LIMITS.settleMs)

      // Right before the picture: the consent style put back if the page removed it, and which platforms' dialogs it
      // keeps out. A check that cannot answer leaves the picture as it is (null).
      const consent = await checkConsent(cdp, mainFrameId)

      // The window only: no clip and no captureBeyondViewport, so the picture is the first screen as drawn. The main
      // frame's document is read before and after: one that changed while it was drawn is not the page these facts
      // describe.
      const before = (await cdp.send('Page.getFrameTree')).frameTree.frame
      const shot = await cdp.send('Page.captureScreenshot', { format: 'webp', quality: PICTURE_WEBP_QUALITY })
      if (!shot || !shot.data) throw new Error('picture: chrome returned no screenshot data')
      const after = (await cdp.send('Page.getFrameTree')).frameTree.frame
      const drawn = documents.get(after.loaderId) ?? { status: 0, remoteIP: '' }
      const picture = {
        data: shot.data,
        width: PICTURE_VIEWPORT.width,
        height: PICTURE_VIEWPORT.height,
        status: drawn.status,
        // For server.mjs only: it decides with them and never sends them on (the address is not logged or answered).
        final: { url: after.url, remoteIP: drawn.remoteIP, moved: before.loaderId !== after.loaderId },
        // For server.mjs's log line only: platform names from the fixed list, and counts.
        consent,
      }
      // With the egress proxy on, every document reaches Chrome from the proxy on 127.0.0.1, so the final page also
      // carries the port Chrome took it from, this job's proxy port, and the addresses the proxy connected to for its
      // host: the proxy is the witness of where it came from (proxiedFinalPageProblem in picture-page.mjs). With the
      // proxy off nothing is added.
      if (egressProxy) {
        const proxy = await egressProxy
        let host = ''
        try {
          host = new URL(after.url).hostname
        } catch { /* not a web page: no host, so no record */ }
        picture.final.remotePort = ports.get(after.loaderId) ?? 0
        picture.final.proxy = { port: proxy.port, addresses: host ? proxy.connectedTo(host) : [] }
      }
      return picture
    })(), PICTURE_LIMITS.budgetMs, 'picture')
    // When the line settles the race, the flow is abandoned: its later end is of no interest.
    flow.catch(() => {})
    const out = await Promise.race([flow, atLine.then(() => null)])
    // Past the line there is no picture: half a page is not the person's site.
    if (out === null || memory.tripped()) throw new Error('picture: stopped at the memory line')
    return out
  } catch (err) {
    if (memory.tripped()) throw new Error('picture: stopped at the memory line')
    throw err
  } finally {
    memory.stop()
    if (cdp) cdp.close()
    try {
      await chrome.kill()
    } catch (err) {
      log('warn', 'chrome kill failed', { error: String(err) })
    }
  }
}

// --- the job loop: one message, one job, then exit --------------------------

const JOBS = {
  run: (url, strategy) => runLighthouse(url, strategy),
  capture: (url, strategy) => runCdpCapture(url, strategy),
  pdf: (url) => runCdpPdf(url),
  verify: (url) => runVerify(url),
  scan: (url, globals) => runScan(url, globals),
  picture: (url) => runPicture(url),
}

// An error escaping a job's own handling must still produce an answer, never a
// silent hang: the parent would otherwise wait for its deadline.
const answer = (msg) => new Promise((resolve) => process.send(msg, () => resolve()))

process.once('message', async (job) => {
  try {
    const fn = JOBS[job && job.kind]
    if (!fn) throw new Error(`unknown job kind ${job && job.kind}`)
    const result = await fn(...(job.args || []))
    await answer({ type: 'result', result })
  } catch (err) {
    // The parent may already be gone (it was killed); then there is no one to
    // tell, and the job's own finally has already killed Chrome. Exit cleanly.
    try {
      await answer({ type: 'error', message: String(err && err.message ? err.message : err) })
    } catch { /* channel closed */ }
  }
  process.exit(0)
})
