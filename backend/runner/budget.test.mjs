import { test } from 'node:test'
import assert from 'node:assert/strict'
import { deriveBudget } from './budget.mjs'

// The runner's time budget used to be four independent literals in three files.
// Two of them contradicted each other, and both contradictions surfaced to the
// customer as their own site failing. These tests assert the RELATIONSHIPS, not
// the numbers — a relationship is what was actually broken, and pinning literals
// would just re-encode today's values without preventing tomorrow's drift.

test('the defaults are internally consistent', () => {
  const b = deriveBudget({})
  assert.deepEqual(b.problems, [], `default budget reports problems: ${b.problems.join('; ')}`)
})

test('the Chrome launch ceiling is ADDITIVE to the run ceiling', () => {
  // This is the fact the old numbers missed: the launch is raced separately and
  // BEFORE the Lighthouse run, so the worst case is the sum, not the larger.
  const b = deriveBudget({ LAUNCH_TIMEOUT_MS: '30000', RUN_TIMEOUT_MS: '120000' })
  assert.equal(b.worstCaseRunMs, 150_000)
})

test('the drain covers the longest run it might be draining', () => {
  // SHUTDOWN_GRACE_MS was 135s against a 150s worst case, so the drain killed
  // the very runs it exists to protect — on every deploy, for the slowest sites.
  const b = deriveBudget({})
  assert.ok(
    b.shutdownGraceMs >= b.worstCaseRunMs,
    `drain ${b.shutdownGraceMs}ms is shorter than the longest legal run ${b.worstCaseRunMs}ms`,
  )
})

test('the drain FOLLOWS the run ceiling instead of being set independently', () => {
  // The regression guard for the whole point of this module: raising the run
  // timeout must move the drain with it, with no second edit.
  const base = deriveBudget({})
  const longer = deriveBudget({ RUN_TIMEOUT_MS: '240000' })
  assert.ok(
    longer.shutdownGraceMs > base.shutdownGraceMs,
    'doubling RUN_TIMEOUT_MS left the drain unchanged; the two constants have come apart again',
  )
  assert.ok(longer.shutdownGraceMs >= longer.worstCaseRunMs)
})

test('the client budget covers the longest run', () => {
  const b = deriveBudget({})
  assert.ok(
    b.clientBudgetMs >= b.worstCaseRunMs,
    `client budget ${b.clientBudgetMs}ms abandons runs this runner may still legitimately be executing (${b.worstCaseRunMs}ms)`,
  )
})

test('the queue admits only what the caller can actually wait out', () => {
  // MAX_QUEUE was 8 while the caller could not outlast even one run ahead of it.
  // So the 503 that means "busy, not broken" never fired: callers timed out, and
  // three timed-out runs write an error row against a healthy site.
  const b = deriveBudget({})
  assert.ok(b.maxQueue >= 1, 'a queue of zero admits nothing at all')
  assert.ok(
    b.maxQueue * b.worstCaseRunMs <= b.clientBudgetMs,
    `${b.maxQueue} slots x ${b.worstCaseRunMs}ms exceeds the caller's ${b.clientBudgetMs}ms budget; ` +
      'the last slots can only ever produce a timeout',
  )
})

test('a generous client budget earns more queue slots', () => {
  // The projection is real arithmetic, not a hardcoded 1.
  const b = deriveBudget({ CLIENT_BUDGET_MS: String(150_000 * 4) })
  assert.equal(b.maxQueue, 4)
})

test('an explicit too-short drain is REPORTED, not silently accepted', () => {
  const b = deriveBudget({ SHUTDOWN_GRACE_MS: '1000' })
  assert.equal(b.shutdownGraceMs, 1000, 'an explicit override must still be honoured')
  assert.ok(
    b.problems.some(p => p.includes('SHUTDOWN_GRACE_MS')),
    'a drain shorter than a legal run was accepted without complaint',
  )
})

test('a pod grace period too short for the drain is reported, counting preStop', () => {
  // The kubelet starts counting BEFORE preStop runs, so the process only ever
  // has (grace - preStop) seconds. Ignoring preStop is how a grace period that
  // looks sufficient turns out not to be.
  const b = deriveBudget({ TERMINATION_GRACE_SECONDS: '156', PRESTOP_SLEEP_SECONDS: '5' })
  assert.ok(
    b.problems.some(p => p.includes('terminationGracePeriodSeconds')),
    '151s of usable grace against a 155s drain was accepted; the drain is decorative',
  )
})

test('a pod grace period with room to spare is not reported', () => {
  // The positive control. Without it, a check that always reports a problem
  // would pass the test above.
  const b = deriveBudget({ TERMINATION_GRACE_SECONDS: '175', PRESTOP_SLEEP_SECONDS: '5' })
  assert.deepEqual(b.problems, [], `a sufficient grace period was reported as a problem: ${b.problems.join('; ')}`)
})

test('an undeclared pod grace period is skipped rather than guessed', () => {
  // There is no downward-API field for terminationGracePeriodSeconds, so it must
  // be passed explicitly. Absent means "unknown", and inventing a value would
  // produce a confident warning about a number nobody set.
  const b = deriveBudget({})
  assert.equal(b.terminationGraceSeconds, 0)
  assert.ok(!b.problems.some(p => p.includes('terminationGracePeriodSeconds')))
})

test('a non-numeric override falls back to the default instead of poisoning the arithmetic', () => {
  // Number('') is 0 and Number('abc') is NaN. NaN makes every comparison below
  // false, which would silently make all the guards above vacuous — the worst
  // possible failure for a module whose entire job is checking relationships.
  for (const bad of ['', 'abc', '0', '-5', undefined]) {
    const b = deriveBudget({ RUN_TIMEOUT_MS: bad })
    assert.equal(b.runTimeoutMs, 120_000, `RUN_TIMEOUT_MS=${JSON.stringify(bad)} was not rejected`)
    assert.ok(Number.isFinite(b.worstCaseRunMs), 'worstCaseRunMs became non-finite')
    assert.deepEqual(b.problems, [])
  }
})

test('a client budget below the longest run is REPORTED', () => {
  // This guard had no test: replacing `if (clientBudgetMs < worstCaseRunMs)`
  // with `if (false)` survived the whole file. The test above it asserts the
  // relationship holds for the DEFAULTS, which is a statement about two literals
  // rather than about the check — the two other problem-pushes each have a
  // dedicated case, and this was the one that did not.
  const b = deriveBudget({ CLIENT_BUDGET_MS: '60000' }) // below the 150s worst case
  assert.ok(
    b.problems.some(p => p.includes('CLIENT_BUDGET_MS')),
    'a client budget that abandons runs the runner is still legitimately executing was accepted silently',
  )
})

test('a client budget with room to spare is not reported — the positive control', () => {
  const b = deriveBudget({ CLIENT_BUDGET_MS: '300000' })
  assert.ok(!b.problems.some(p => p.includes('CLIENT_BUDGET_MS')))
})

test('the socket ceiling sits above the longest legal run', () => {
  // requestTimeoutMs becomes server.requestTimeout. Below a legal run, Node
  // severs the connection before the run it is waiting for can finish — which
  // reaches the Go client as a request error and is stored as the SITE failing.
  // It was derived with that invariant stated in a comment and asserted nowhere.
  const b = deriveBudget({})
  assert.ok(
    b.requestTimeoutMs > b.worstCaseRunMs,
    `socket ceiling ${b.requestTimeoutMs}ms does not clear the longest legal run ${b.worstCaseRunMs}ms`,
  )
  // And it follows the run ceiling rather than being a literal.
  const longer = deriveBudget({ RUN_TIMEOUT_MS: '240000' })
  assert.ok(longer.requestTimeoutMs > longer.worstCaseRunMs)
  assert.ok(longer.requestTimeoutMs > b.requestTimeoutMs, 'the socket ceiling did not move with the run ceiling')
})
