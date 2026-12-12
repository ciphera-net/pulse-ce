// Pulse Lighthouse runner — a deliberately dumb HTTP wrapper around ONE
// Lighthouse run.
//
// The Go checker owns everything interesting: it calls this three times per
// (site, strategy), picks the median run by performance score, and stores that
// one run whole. Splitting it that way keeps the median rule in Go where it is
// unit-testable and mutation-testable, and keeps this process stateless enough
// that a crash mid-sweep costs one run rather than a check.
//
// THREE PROPERTIES THIS FILE EXISTS TO GUARANTEE
//
//   1. RUNS ARE SERIALISED. Lighthouse measures wall-clock timings on a CPU it
//      assumes is otherwise idle. Two concurrent runs on one pod do not merely
//      run slower — they corrupt each other's TBT/TTI/Speed Index with the other
//      run's CPU contention, and the numbers still look plausible. The mutex
//      below is a correctness control, not a throughput knob. It is enforced
//      here rather than only in the caller because the scheduled sweep and the
//      manual "Run Check" button are independent callers that cannot see each
//      other.
//
//   2. EVERY RUN GETS A FRESH BROWSER. chrome-launcher makes a new temp profile
//      per launch, so no cache, cookie, service worker or HSTS entry from one
//      customer's site can influence the next one's measurement — or be
//      observable from it.
//
//   3. THE PROCESS NEVER OUTLIVES A WEDGED RUN. Chrome is killed in a finally
//      block and the run is raced against a hard timeout, because a Lighthouse
//      run that hangs would otherwise hold the mutex forever and silently stop
//      every check on the platform.
//
// ⚠️ SSRF. This service points a browser at URLs derived from customer-supplied
// site domains, and the caller stores a SCREENSHOT of the result. A domain whose
// A record points at a cluster Service IP, the node privnet, or the Exoscale
// metadata endpoint would otherwise be rendered and photographed. The check
// below refuses those addresses, but it is DEFENCE IN DEPTH ONLY — it cannot
// survive DNS rebinding or an HTTP redirect, both of which Chrome resolves
// itself, after this check has run. The control that actually holds is the
// egress NetworkPolicy in Infra/Kubernetes/workloads/lighthouse-runner/, which
// filters the packet no matter how Chrome got to the address. Do not delete
// that policy on the grounds that "the app already validates the URL".

import http from 'node:http'
import { readFileSync } from 'node:fs'
import { deriveBudget } from './budget.mjs'
import { watchForAbandon } from './abandon.mjs'
import { checkPdfTarget, parseAllowedOrigins } from './pdf-target.mjs'
import { runInChild, killLiveJobs } from './child-job.mjs'
import { createJobQueue } from './job-queue.mjs'
import { timingSafeEqual } from 'node:crypto'
import { lookup } from 'node:dns/promises'
import { assertPublicTarget as assertPublic, refusalKind } from './public-address.mjs'
import { failureCause } from './log-cause.mjs'
import { servedPaths, TOKEN_ENV, checkScanTarget, checkGlobals, SCANS_BEFORE_EXIT } from './scan-page.mjs'
import { checkPictureTarget, finalPageRule, PICTURES_BEFORE_EXIT } from './picture-page.mjs'
import { readConsentCheck } from './consent-hide.mjs'
import { verifyRequest, verifyRefusalAnswer } from './verify-page.mjs'
import { containerCeiling } from './memory-watch.mjs'
import { wipeRequested, wipeScratch } from './scratch-wipe.mjs'

// Read off disk rather than through an import: lighthouse's package `exports`
// map does not publish ./package.json, so importing it throws
// ERR_PACKAGE_PATH_NOT_EXPORTED on some Node versions. This is informational
// only — the version STORED against each check comes from the run's own
// lhr.lighthouseVersion, which cannot drift from what actually ran.
const LIGHTHOUSE_VERSION = (() => {
  try {
    const raw = readFileSync(new URL('./node_modules/lighthouse/package.json', import.meta.url), 'utf8')
    return JSON.parse(raw).version
  } catch {
    return 'unknown'
  }
})()

const PORT = Number(process.env.PORT || 8086)

// One image, three Deployments (18-11-2026, review C1; 05-12-2026): RUNNER_MODE=lighthouse (the default)
// serves the customer jobs, RUNNER_MODE=scan serves only the site scan, RUNNER_MODE=picture serves only the
// site picture. Each reads its own token. See scan-page.mjs and picture-page.mjs.
const MODE = process.env.RUNNER_MODE || 'lighthouse'
const PATHS = servedPaths(MODE)
if (!PATHS) {
  console.error(JSON.stringify({ level: 'error', msg: `RUNNER_MODE must be lighthouse, scan or picture, got ${MODE}` }))
  process.exit(1)
}

// A fresh container of a runner that loads strangers' pages starts on empty scratch space (scratch-wipe.mjs; the
// picture and scan runners' manifests set RUNNER_WIPE_TMP=1). One that cannot clear it does not start.
if (wipeRequested(process.env)) {
  try {
    const entries = wipeScratch()
    console.log(JSON.stringify({ time: new Date().toISOString(), level: 'info', msg: 'scratch space emptied', entries }))
  } catch (err) {
    console.error(JSON.stringify({ level: 'error', msg: 'scratch space could not be emptied', error: String(err) }))
    process.exit(1)
  }
}

// The modes that load pages strangers chose (the scan, the picture) retire after this many jobs (review C7):
// the process stops taking work, lets the jobs in flight finish and exits, and Kubernetes starts a fresh
// container. The Lighthouse runner never retires.
const JOBS_BEFORE_EXIT = { scan: SCANS_BEFORE_EXIT, picture: PICTURES_BEFORE_EXIT }[MODE] ?? null
const TOKEN = process.env[TOKEN_ENV[MODE]] || ''

// Every time budget in this file is DERIVED — see budget.mjs for why they stopped
// being independent constants. `problems` is non-empty when an env override has
// made them contradict each other.
const BUDGET = deriveBudget(process.env)
const { runTimeoutMs: RUN_TIMEOUT_MS, maxQueue: MAX_QUEUE, worstCaseRunMs: WORST_CASE_RUN_MS } = BUDGET

// The origins /pdf may print (PULSE-133): the Pulse app's report print pages, nothing else.
const PDF_ORIGINS = parseAllowedOrigins(process.env)

// Whether a picture's final page may leave (picture-page.mjs): finalPageProblem, or with the Community Edition's egress
// proxy on (RUNNER_EGRESS_PROXY, as the jobs read it), the rule that takes the proxy as the witness of where it came from.
const pictureProblem = finalPageRule(process.env)

if (!TOKEN) {
  console.error(JSON.stringify({ level: 'error', msg: `${TOKEN_ENV[MODE]} is required` }))
  process.exit(1)
}

const log = (level, msg, fields = {}) =>
  console.log(JSON.stringify({ time: new Date().toISOString(), level, msg, ...fields }))

// --- auth ------------------------------------------------------------------

// Constant-time compare that does not leak the expected length. timingSafeEqual
// throws on a length mismatch, so comparing raw buffers would turn "wrong
// length" into a fast path distinguishable from "wrong bytes".
const TOKEN_BUF = Buffer.from(TOKEN)
function tokenMatches(presented) {
  const buf = Buffer.from(presented)
  if (buf.length !== TOKEN_BUF.length) {
    // Still burn a comparison so the reject path costs the same either way.
    timingSafeEqual(TOKEN_BUF, TOKEN_BUF)
    return false
  }
  return timingSafeEqual(buf, TOKEN_BUF)
}

function authorized(req) {
  const header = req.headers.authorization || ''
  if (!header.startsWith('Bearer ')) return false
  return tokenMatches(header.slice('Bearer '.length))
}

// --- target validation -----------------------------------------------------

// The refused ranges and the check itself live in public-address.mjs (tested there; review C3). They mirror the egress
// NetworkPolicy's `except` list, and the policy is the control that holds. A refusal carries its kind (invalid, dns,
// not_public), which is what a log line names: its message names the host.
const assertPublicTarget = (raw) => assertPublic(raw, lookup)

// --- the jobs: one child process each (PULSE-138) ---------------------------
//
// Lighthouse, the CDP capture and the PDF print run in job-child.mjs, a process
// forked per job that exits when the job ends. Their memory used to accumulate
// in THIS process until the pod was OOMKilled (07-10-2026); see child-job.mjs.
const JOB_CHILD = new URL('./job-child.mjs', import.meta.url)
// The child enforces launch + run timeouts itself and kills its Chrome in a
// finally. This outer deadline only catches a child that cannot (wedged event
// loop, killed mid-cleanup): the worst legal job plus room for process start-up
// (measured ~0.7 s to import Lighthouse, paid per job now) and the kill itself.
// ⚠️ It can exceed SHUTDOWN_GRACE_MS; that is safe because the drain's forced
// exit below kills every live job first (killLiveJobs), rather than leaving one
// running past the server that supervises it.
const JOB_DEADLINE_MS = WORST_CASE_RUN_MS + 15_000
const runJob = (kind, args) => runInChild(JOB_CHILD, { kind, args }, { deadlineMs: JOB_DEADLINE_MS, log })

// --- serialisation ---------------------------------------------------------

// admitted counts requests the server has ACCEPTED but not yet finished — the
// number the admission check reads. The queue's depth counts what has reached
// the serialised queue, which is strictly later and is observability only.
let admitted = 0
const queue = createJobQueue()

// The scan and picture runners retire after JOBS_BEFORE_EXIT jobs (review C7): they stop taking work,
// let the jobs in flight finish, and exit; Kubernetes starts a fresh container. A page that ever got code
// running in this process keeps it for that long at most.
let jobsDone = 0
let retiring = false

// Counts one finished job of a retiring mode, and retires the process at its limit.
function countJob(reason) {
  jobsDone++
  if (JOBS_BEFORE_EXIT !== null && jobsDone >= JOBS_BEFORE_EXIT) retire(reason)
}

// Jobs run strictly one at a time (property 1). An install check (/verify) takes
// the priority lane: it starts when the job in flight ends, ahead of jobs still
// waiting, and never beside one. See job-queue.mjs.
function serialize(fn, opts) {
  return queue.enqueue(fn, opts)
}

// --- http ------------------------------------------------------------------

function send(res, status, body) {
  const payload = JSON.stringify(body)
  res.writeHead(status, {
    'Content-Type': 'application/json',
    'Content-Length': Buffer.byteLength(payload),
  })
  res.end(payload)
}

function readJSON(req, limitBytes = 64 * 1024) {
  return new Promise((resolve, reject) => {
    let size = 0
    const chunks = []
    req.on('data', chunk => {
      size += chunk.length
      if (size > limitBytes) {
        reject(new Error('request body too large'))
        req.destroy()
        return
      }
      chunks.push(chunk)
    })
    req.on('end', () => {
      try {
        resolve(JSON.parse(Buffer.concat(chunks).toString('utf8') || '{}'))
      } catch (err) {
        reject(new Error(`invalid JSON body: ${err.message}`))
      }
    })
    req.on('error', reject)
  })
}

const server = http.createServer(async (req, res) => {
  const url = new URL(req.url, 'http://localhost')

  if (req.method === 'GET' && url.pathname === '/healthz') {
    // Unauthenticated on purpose: the kubelet's probe originates from the node,
    // not from a pod, and carries no credentials. It reports only the pinned
    // version and the queue depth — nothing a caller could not already infer.
    //
    // 🔑 503 WHEN THE VERSION IS UNKNOWN, and this is the readinessProbe target.
    // A runner that cannot identify its own Lighthouse version is not a usable
    // measurement instrument: it would keep producing scores against an
    // unrecorded engine, which is audit finding F1 reintroduced one layer down.
    // Failing readiness makes Kubernetes enforce that — the pod never joins the
    // Service and the deploy pipeline's convergence gate fails — instead of a
    // pipeline step that could only notice it once, at deploy time.
    // A scan runner that is retiring (review C7) answers 503 too, so the Service stops sending it work
    // while it drains.
    const healthy = LIGHTHOUSE_VERSION !== 'unknown' && !retiring
    return send(res, healthy ? 200 : 503, {
      status: retiring ? 'retiring' : healthy ? 'ok' : 'degraded',
      mode: MODE,
      lighthouse_version: LIGHTHOUSE_VERSION,
      chrome_version: process.env.CHROME_VERSION || null,
      queue_depth: queue.depth,
      admitted,
      max_queue: MAX_QUEUE,
      // Non-empty when env overrides have made the time budgets contradict each
      // other. Surfaced rather than swallowed — see budget.mjs.
      budget_problems: BUDGET.problems,
    })
  }

  if (req.method !== 'POST' || !PATHS.includes(url.pathname)) {
    return send(res, 404, { error: 'not found' })
  }
  const mode = url.pathname.slice(1)

  if (!authorized(req)) {
    return send(res, 401, { error: 'unauthorized' })
  }

  // 🔑 ADMISSION IS COUNTED HERE, BEFORE ANY await.
  //
  // The counter used to be incremented inside serialize(), which is not reached
  // until after `await readJSON(req)` AND `await assertPublicTarget(target)` —
  // the latter a live DNS lookup. Every request arriving inside that window
  // observed the same stale depth, so the limit was not the bound it claimed to
  // be. Incrementing at the decision point, and decrementing on EVERY exit path
  // via the finally below, makes the check and the counter refer to one instant.
  if (admitted >= MAX_QUEUE || retiring) {
    log('warn', 'runner busy, rejecting run', { admitted, max_queue: MAX_QUEUE, retiring })
    // 503, not a timeout. This is the signal that says "busy, not broken" — the
    // caller can distinguish it from a 502 and must not store it as the site's
    // failure. It never fired while MAX_QUEUE was 8, because the caller's
    // deadline expired long before the eighth slot could be reached.
    return send(res, 503, { error: `runner busy (${admitted} in flight, max ${MAX_QUEUE})` })
  }
  admitted++

  try {
    let body
    try {
      body = await readJSON(req)
    } catch (err) {
      return send(res, 400, { error: err.message })
    }

    if (mode === 'pdf') {
      // Refused before any browser starts: only a report print page on an allowed origin.
      const checked = checkPdfTarget(body.url, PDF_ORIGINS)
      if (!checked.ok) return send(res, 400, { error: checked.error })
      const host = checked.url.host
      try {
        await assertPublicTarget(checked.url.href)
      } catch (err) {
        log('warn', 'refused pdf target', { host, error: err.message })
        return send(res, 400, { error: err.message })
      }
      const callerGone = watchForAbandon(res)
      const startedAt = Date.now()
      const pdf = await serialize(() => {
        if (callerGone()) {
          throw new Error('caller disconnected before this print started')
        }
        return runJob('pdf', [checked.url.href])
      })
      log(pdf.ready ? 'info' : 'warn', 'pdf complete', {
        host,
        duration_ms: Date.now() - startedAt,
        bytes: pdf.data.length,
        // false: the page never signalled data-print-ready inside the wait, and was printed as
        // it stood. Worth a look when it repeats.
        signalled_ready: pdf.ready,
      })
      // X-Print-Ready tells the caller whether the page signalled it was drawn. The Go side does
      // not cache an unsignalled print, so a slow render is printed again, never kept.
      res.writeHead(200, {
        'Content-Type': 'application/pdf',
        'Content-Length': pdf.data.length,
        'X-Print-Ready': pdf.ready ? 'true' : 'false',
      })
      res.end(pdf.data)
      return
    }

    if (mode === 'scan') {
      // The site scan (18-11-2026): https, a hostname, "/", nothing else (scan-page.mjs), then the
      // same DNS gate as every mode. pulse-backend checked both already; this refuses a call that
      // did not come through it.
      const checked = checkScanTarget(body.url)
      if (!checked.ok) return send(res, 400, { error: checked.error })
      const globals = checkGlobals(body.globals)
      if (!globals) return send(res, 400, { error: 'globals must be a list of identifiers' })
      const host = new URL(checked.url).hostname
      try {
        await assertPublicTarget(checked.url)
      } catch (err) {
        log('warn', 'refused scan target', { cause: refusalKind(err) })
        return send(res, 400, { error: 'not a public site' })
      }
      const callerGone = watchForAbandon(res)
      const startedAt = Date.now()
      let evidence
      try {
        evidence = await serialize(() => {
          if (callerGone()) {
            throw new Error('caller disconnected before this scan started')
          }
          return runJob('scan', [checked.url, globals])
        })
      } finally {
        countJob('scan limit reached')
      }
      log('info', 'scan complete', {
        duration_ms: Date.now() - startedAt,
        http_status: evidence.page?.status ?? null,
        page_error: evidence.page?.error ?? null,
        requests: evidence.requests?.length ?? 0,
        cookies: evidence.cookies?.length ?? 0,
        scans_done: jobsDone,
      })
      return send(res, 200, { evidence })
    }

    if (mode === 'picture') {
      // The site picture (05-12-2026): https, a hostname, "/", nothing else (picture-page.mjs), then the same
      // DNS gate as every mode. pulse-backend checked both already; this refuses a call that did not come
      // through it. 🔴 No address is logged and no error carries one: it is the choice of somebody who is about
      // to sign up (internal/api/site_lookup.go). A refusal answers one fixed message.
      const checked = checkPictureTarget(body.url)
      if (!checked.ok) return send(res, 400, { error: 'not a home page address' })
      try {
        await assertPublicTarget(checked.url)
      } catch {
        log('warn', 'refused picture target')
        return send(res, 400, { error: 'not a public site' })
      }
      const callerGone = watchForAbandon(res)
      const startedAt = Date.now()
      let picture
      try {
        picture = await serialize(() => {
          if (callerGone()) {
            throw new Error('caller disconnected before this picture started')
          }
          return runJob('picture', [checked.url])
        })
      } catch (err) {
        // The general catch below would log the message; a navigation error can carry a stranger's host in some
        // Chrome builds, so the picture logs its own fixed line and answers without the message.
        log('warn', 'picture failed', {
          duration_ms: Date.now() - startedAt,
          cause: /memory line/.test(String(err?.message)) ? 'memory' : /exceeded/.test(String(err?.message)) ? 'timeout' : 'page',
        })
        if (!res.writableEnded) send(res, 502, { error: 'the picture could not be drawn' })
        return
      } finally {
        countJob('picture limit reached')
      }
      // Where the visit ended decides whether the picture leaves (pictureProblem, above): a redirect or a script can
      // end it on this pod's own loopback. Logged by its fixed reason only, never by where it ended.
      const problem = pictureProblem(picture.final)
      if (problem) {
        log('warn', 'refused picture page', { cause: problem, duration_ms: Date.now() - startedAt })
        return send(res, 400, { error: 'the page did not end on a public site' })
      }
      // The answer is built field by field: what the job reports for the decision above never travels on.
      const answer = { data: picture.data, width: picture.width, height: picture.height, status: picture.status }
      const consent = readConsentCheck(picture.consent)
      log('info', 'picture complete', {
        duration_ms: Date.now() - startedAt,
        bytes: Math.floor((answer.data.length * 3) / 4),
        http_status: answer.status,
        // The consent platforms whose dialogs were kept out of the picture, and how many of their elements were still
        // drawn (consent-hide.mjs): names from its fixed list only (readConsentCheck), null when the check gave none.
        consent_hidden: consent ? consent.hidden : null,
        consent_shown: consent ? consent.shown : null,
        pictures_done: jobsDone,
      })
      return send(res, 200, { picture: answer })
    }

    if (mode === 'verify') {
      // The install check (16-11-2026): the homepage, opened like a visitor's browser would, its
      // visit answered here so nothing is counted. Same SSRF gate as every other mode. A check marked
      // background (08-12-2026) waits behind waiting jobs (verifyRequest). No check's log lines name its
      // address: a refusal is logged by its kind, since its error text names the host (10-12-2026).
      const target = typeof body.url === 'string' ? body.url : ''
      if (!target) return send(res, 400, { error: 'url is required' })
      const how = verifyRequest(body)
      try {
        await assertPublicTarget(target)
      } catch (err) {
        // A name that does not resolve is the check's answer, not a refusal: the homepage gave none, which the check
        // words as such (verifyRefusalAnswer). Nothing was opened either way.
        const cause = refusalKind(err)
        const answer = verifyRefusalAnswer(cause, err.message)
        log(answer.status === 200 ? 'info' : 'warn', answer.status === 200 ? 'verify: the name did not resolve' : 'refused verify target',
          how.logFields({ cause }))
        return send(res, answer.status, answer.body)
      }
      const callerGone = watchForAbandon(res)
      const startedAt = Date.now()
      const evidence = await serialize(() => {
        if (callerGone()) {
          throw new Error('caller disconnected before this check started')
        }
        return runJob('verify', [target])
      }, { priority: how.priority })
      log('info', 'verify complete', how.logFields({
        duration_ms: Date.now() - startedAt,
        http_status: evidence.page?.status ?? null,
        page_error: evidence.page?.error ?? null,
        scripts: evidence.scripts?.length ?? 0,
        sends: evidence.sends?.length ?? 0,
      }))
      return send(res, 200, { evidence })
    }

    const target = typeof body.url === 'string' ? body.url : ''
    const strategy = body.strategy === 'desktop' ? 'desktop' : body.strategy === 'mobile' ? 'mobile' : ''
    if (!target) return send(res, 400, { error: 'url is required' })
    if (!strategy) return send(res, 400, { error: 'strategy must be mobile or desktop' })

    try {
      await assertPublicTarget(target)
    } catch (err) {
      log('warn', 'refused target', { cause: refusalKind(err) })
      return send(res, 400, { error: err.message })
    }

    // Nothing used to cancel work whose caller had gone. A run the Go client
    // abandoned at its deadline still held the mutex for its full duration and
    // still delayed everyone behind it. We cannot safely interrupt a Lighthouse
    // run that has already started — killing Chrome mid-measurement is the
    // contamination this service exists to prevent — but we CAN decline to start
    // one nobody is waiting for.
    // 🔴 res, NOT req. On a fully-consumed request the REQUEST stream has already
    // closed by this point, so a listener on it never fires — measured in both
    // directions; see abandon.mjs. The first version of this guard was dead code
    // that read exactly like a working one.
    const callerGone = watchForAbandon(res)

    const startedAt = Date.now()

    if (mode === 'capture') {
      const shot = await serialize(() => {
        if (callerGone()) {
          throw new Error('caller disconnected before this run started')
        }
        return runJob('capture', [target, strategy])
      })
      const consent = readConsentCheck(shot.consent)
      log('info', 'capture complete', {
        strategy,
        renderer: 'chrome-cdp',
        duration_ms: Date.now() - startedAt,
        screenshot_bytes: shot.data.length,
        width: shot.width,
        height: shot.height,
        neutralised: shot.neutralised,
        graded: shot.quality?.graded ?? false,
        paint_gap_bands: shot.quality?.paintGapBands ?? null,
        paint_gap_share: shot.quality?.gapShare ?? null,
        render_skipped_bands: shot.quality?.renderSkippedBands ?? null,
        http_status: shot.quality?.httpStatus ?? null,
        frames: shot.quality?.frames ?? null,
        // The consent platforms whose dialogs were kept out of the capture, and how many of their elements were still
        // drawn (consent-hide.mjs): names from its fixed list only (readConsentCheck), null when the check gave none.
        // They stay in this log line: the answer below never carries them. consent_released: the platforms whose
        // scroll lock the capture released (CONSENT_SCROLL_LOCKS), from the same fixed list.
        consent_hidden: consent ? consent.hidden : null,
        consent_shown: consent ? consent.shown : null,
        consent_released: consent ? consent.released : null,
      })
      return send(res, 200, {
        renderer: 'chrome-cdp',
        screenshot: {
          data: shot.data,
          width: shot.width,
          height: shot.height,
          // The runner MEASURES; the Go caller DECIDES. Keeping the verdict out
          // of here matches this service's contract — the checker owns every
          // interesting rule so the rule stays unit-testable in Go.
          quality: shot.quality,
        },
      })
    }

    const lhr = await serialize(() => {
      if (callerGone()) {
        throw new Error('caller disconnected before this run started')
      }
      return runJob('run', [target, strategy])
    })

    log('info', 'run complete', {
      strategy,
      duration_ms: Date.now() - startedAt,
      lighthouse_version: lhr.lighthouseVersion,
      performance: lhr.categories?.performance?.score ?? null,
    })
    // The Lighthouse Result is returned under `lighthouseResult` — the SAME
    // envelope key the PSI API used. PSI's lighthouseResult IS an LHR, so the
    // Go parser needs no new shape and five months of stored rows stay
    // comparable field-for-field with the new ones.
    return send(res, 200, { lighthouseResult: lhr })
  } catch (err) {
    const message = String(err && err.message ? err.message : err)
    // By its class: the message can name the page the job opened (a customer's site, a stranger's address). It goes
    // back in the answer, where pulse-backend stores it for triage.
    log('error', 'run failed', { mode, cause: failureCause(err) })
    // 502: the run itself failed, the runner is fine. The caller distinguishes
    // this from 401/400/503 and writes a status='error' check row.
    // The socket may already be gone if this was an abandoned run — writing to a
    // closed response would throw inside the catch and lose the decrement.
    if (!res.writableEnded) send(res, 502, { error: message })
    return
  } finally {
    admitted--
  }
})

// Lighthouse runs can outlast a default 2-minute socket timeout; the run's own
// RUN_TIMEOUT_MS is the authority on how long a request may take.
server.requestTimeout = BUDGET.requestTimeoutMs
server.headersTimeout = 30_000
server.keepAliveTimeout = 65_000

server.listen(PORT, () => {
  log('info', 'lighthouse runner listening', {
    port: PORT,
    mode: MODE,
    lighthouse_version: LIGHTHOUSE_VERSION,
    launch_timeout_ms: BUDGET.launchTimeoutMs,
    run_timeout_ms: RUN_TIMEOUT_MS,
    worst_case_run_ms: WORST_CASE_RUN_MS,
    client_budget_ms: BUDGET.clientBudgetMs,
    max_queue: MAX_QUEUE,
    shutdown_grace_ms: BUDGET.shutdownGraceMs,
    termination_grace_seconds: BUDGET.terminationGraceSeconds || null,
  })
  if (MODE === 'scan' || MODE === 'picture') {
    // The memory line each scan or picture keeps under (memory-watch.mjs, review §10 S1). Without a
    // readable cgroup v2 limit there is none, and a page that eats memory takes this whole container
    // down again: said loudly here, once, rather than discovered at the next OOM.
    const ceiling = containerCeiling()
    if (ceiling === null) log('warn', `${MODE} memory line unavailable: no readable cgroup v2 memory.max`)
    else log('info', `${MODE} memory line`, { ceiling_mib: Math.round(ceiling / 1048576) })
  }
  // Loud, not fatal, and the distinction is deliberate. A contradictory budget
  // degrades to "a run may be cut short and retried next period"; refusing to
  // boot would turn a manifest typo into a CrashLoopBackOff that takes the whole
  // feature down. It is also reported by /healthz so it is visible without log
  // archaeology.
  for (const problem of BUDGET.problems) {
    log('error', 'runner time budget is inconsistent', { problem })
  }
})

// Drain rather than drop. server.close() stops accepting new connections and
// resolves once in-flight requests finish, so a rolling update lets the
// current Lighthouse run complete instead of killing it — a killed run reaches
// the Go checker as a failure and can turn a healthy site's check into an error
// row for no reason other than that we deployed.
//
// ⚠️ This value and the pod's terminationGracePeriodSeconds are one setting in
// two files. SHUTDOWN_GRACE_MS must stay BELOW the pod's grace period or the
// kubelet SIGKILLs us before the drain finishes and the drain is decorative.
const SHUTDOWN_GRACE_MS = BUDGET.shutdownGraceMs

// One drain, whoever asks first: a signal (a rollout) or the scan runner's retirement.
let draining = false
function drainAndExit(reason) {
  if (draining) return
  draining = true
  log('info', 'draining before shutdown', { reason, grace_ms: SHUTDOWN_GRACE_MS })
  server.close(() => {
    log('info', 'drained cleanly')
    process.exit(0)
  })
  setTimeout(() => {
    log('warn', 'grace period expired with a run still in flight; exiting anyway')
    // A forked job does not die with this process: take it, and its Chrome, down
    // first, or it runs on un-managed until the kubelet's hard kill.
    killLiveJobs()
    process.exit(0)
  }, SHUTDOWN_GRACE_MS).unref()
}

// Only the scan and picture runners retire; a signal drains exactly as it always has.
function retire(reason) {
  retiring = true
  drainAndExit(reason)
}

for (const signal of ['SIGTERM', 'SIGINT']) {
  process.on(signal, () => drainAndExit(signal))
}
