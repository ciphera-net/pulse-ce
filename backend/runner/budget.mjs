// ---------------------------------------------------------------------------
// ONE COHERENT TIME BUDGET FOR THE RUNNER.
//
// These numbers used to be four independent constants spread across three files
// — server.mjs, internal/pagespeed/runner.go, and the Kubernetes manifest — and
// they did not agree with each other. Two disagreements had product
// consequences, and both presented as the CUSTOMER'S SITE failing:
//
//   * SHUTDOWN_GRACE_MS was 135_000 while one run may legally take 150_000 ms
//     (a 30s Chrome launch ceiling raced BEFORE, and therefore ADDITIVE to, the
//     120s Lighthouse ceiling). The drain exists precisely so a rolling update
//     lets an in-flight run finish; at 135s it killed the very runs it was
//     written to protect. On the slowest customer sites that recurs on every
//     deploy, and the Go checker records it as a status='error' row.
//
//   * MAX_QUEUE was 8, advertising eight slots to a client whose own deadline
//     could not outlast even one full run ahead of it. So the 503 that means
//     "busy, not broken" never fired; callers timed out instead, and three
//     timed-out runs write an error row against a perfectly healthy site.
//
// Deriving everything from two inputs means a future change to RUN_TIMEOUT_MS
// cannot silently invalidate the drain or the queue again. That is the whole
// point of this module existing rather than the constants sitting inline.
// ---------------------------------------------------------------------------

/**
 * Derive the runner's complete time budget from the environment.
 *
 * Pure: it reads nothing but the object it is given, so the arithmetic that
 * used to be four unrelated literals is one function with one test.
 *
 * @param {Record<string, string|undefined>} env
 */
export function deriveBudget(env = {}) {
  const num = (key, fallback) => {
    const raw = env[key]
    if (raw === undefined || raw === null || raw === '') return fallback
    const v = Number(raw)
    // A non-numeric or non-positive override is a configuration mistake. Taking
    // the default and SAYING SO beats silently running on NaN, which would make
    // every comparison below false and every guard here vacuous.
    return Number.isFinite(v) && v > 0 ? v : fallback
  }

  // A Chrome launch is raced separately and BEFORE the Lighthouse run, so these
  // two ceilings are ADDITIVE. That is the fact the old numbers missed.
  const launchTimeoutMs = num('LAUNCH_TIMEOUT_MS', 30_000)
  const runTimeoutMs = num('RUN_TIMEOUT_MS', 120_000)

  // The longest one POST /run may legally take. Everything else derives from it.
  const worstCaseRunMs = launchTimeoutMs + runTimeoutMs

  // What the Go client allows for one call — internal/pagespeed/runner.go's
  // DefaultRunTimeout. It lives here as a number the RUNNER knows, so admission
  // is decided against the caller's real budget instead of a bare count.
  // ⚠️ The two must agree. runner.go names this file for the same reason.
  const clientBudgetMs = num('CLIENT_BUDGET_MS', 155_000)

  // How many requests may be in flight or waiting at once.
  //
  // A caller can only wait out what its own deadline covers, so this is a
  // projection rather than a guess: floor(155_000 / 150_000) = 1. One run at a
  // time, and a concurrent caller is told 503 IMMEDIATELY rather than waiting
  // for a slot it could never reach. An immediate, attributable "runner busy"
  // is strictly better than a deadline error that reads like a broken site.
  const maxQueue = num('MAX_QUEUE', Math.max(1, Math.floor(clientBudgetMs / worstCaseRunMs)))

  // The drain must be able to cover the longest run it might be draining.
  const shutdownGraceMs = num('SHUTDOWN_GRACE_MS', worstCaseRunMs + 5_000)

  // Node's own socket ceiling has to sit above a legal run or it severs the
  // connection before the run it is waiting for can finish.
  const requestTimeoutMs = worstCaseRunMs + 30_000

  // Declared by the manifest so the pod's grace period can be checked against
  // the drain from inside the process. There is no downward-API field for
  // terminationGracePeriodSeconds, so it has to be passed explicitly; 0 means
  // "not declared" and the check is skipped rather than guessed.
  const terminationGraceSeconds = num('TERMINATION_GRACE_SECONDS', 0)
  const preStopSleepSeconds = num('PRESTOP_SLEEP_SECONDS', 5)

  const problems = []
  if (shutdownGraceMs < worstCaseRunMs) {
    problems.push(
      `SHUTDOWN_GRACE_MS (${shutdownGraceMs}) is below the longest legal run (${worstCaseRunMs}); ` +
        'the drain will kill in-flight runs and store error rows against healthy sites on every deploy',
    )
  }
  if (terminationGraceSeconds > 0) {
    // The kubelet starts counting the grace period BEFORE preStop runs, so the
    // process only ever has (grace - preStop) seconds after SIGTERM.
    const availableMs = (terminationGraceSeconds - preStopSleepSeconds) * 1000
    if (availableMs < shutdownGraceMs) {
      problems.push(
        `terminationGracePeriodSeconds (${terminationGraceSeconds}s) minus preStop (${preStopSleepSeconds}s) ` +
          `leaves ${availableMs}ms, which is less than SHUTDOWN_GRACE_MS (${shutdownGraceMs}ms); ` +
          'the kubelet will SIGKILL before the drain finishes and the drain is decorative',
      )
    }
  }
  if (clientBudgetMs < worstCaseRunMs) {
    problems.push(
      `CLIENT_BUDGET_MS (${clientBudgetMs}) is below the longest legal run (${worstCaseRunMs}); ` +
        'the caller will abandon runs this runner is still legitimately executing',
    )
  }

  return {
    launchTimeoutMs,
    runTimeoutMs,
    worstCaseRunMs,
    clientBudgetMs,
    maxQueue,
    shutdownGraceMs,
    requestTimeoutMs,
    terminationGraceSeconds,
    preStopSleepSeconds,
    problems,
  }
}
