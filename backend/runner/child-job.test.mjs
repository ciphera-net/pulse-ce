import { test } from 'node:test'
import assert from 'node:assert/strict'
import { runInChild, killLiveJobs, liveJobCount } from './child-job.mjs'

const FAKE = new URL('./testdata/fake-job-child.mjs', import.meta.url)
const alive = (pid) => {
  try { process.kill(pid, 0); return true } catch { return false }
}
const recorder = () => {
  const killed = []
  return { killed, killGroup: (pgid) => killed.push(pgid) }
}

test('a job that answers resolves with its result, from a process that has exited', async () => {
  const { killed, killGroup } = recorder()
  const r = await runInChild(FAKE, { kind: 'ok', args: ['https://ciphera.net', 'desktop'] }, { deadlineMs: 10_000, killGroup })
  assert.deepEqual(r.echo, ['https://ciphera.net', 'desktop'])
  assert.notEqual(r.pid, process.pid, 'the job must not run in the server process')
  assert.equal(alive(r.pid), false, 'the child must have exited before the promise settled')
  assert.deepEqual(killed, [])
})

test("a job's own error reaches the caller verbatim", async () => {
  await assert.rejects(
    runInChild(FAKE, { kind: 'fail', args: [] }, { deadlineMs: 10_000 }),
    { message: 'navigation failed: net::ERR_CERT_COMMON_NAME_INVALID' },
  )
})

test('a normal finish never kills the reported chrome group (its pid may be reused)', async () => {
  const { killed, killGroup } = recorder()
  const r = await runInChild(FAKE, { kind: 'ok-with-chrome', args: [424242] }, { deadlineMs: 10_000, killGroup })
  assert.equal(r, 'done')
  assert.deepEqual(killed, [])
})

test('a child that dies without answering is an error, and its chrome group is killed', async () => {
  const { killed, killGroup } = recorder()
  await assert.rejects(
    runInChild(FAKE, { kind: 'die', args: [434343] }, { deadlineMs: 10_000, killGroup }),
    /exited without an answer \(code 3/,
  )
  assert.deepEqual(killed, [434343])
})

test('a child past its deadline is killed, and so is its chrome group', async () => {
  const { killed, killGroup } = recorder()
  const started = Date.now()
  await assert.rejects(
    runInChild(FAKE, { kind: 'hang', args: [454545] }, { deadlineMs: 500, killGroup }),
    /exceeded 500 ms and was killed/,
  )
  assert.ok(Date.now() - started < 5_000, 'the deadline must actually bound the wait')
  assert.deepEqual(killed, [454545])
})

test('the default killGroup really ends an orphaned browser process group', async () => {
  // Capture the fake browser's pid as the supervisor sees it.
  let reported = null
  const killGroup = (pgid) => {
    reported = pgid
    process.kill(-pgid, 'SIGKILL') // what the default does
  }
  await assert.rejects(
    runInChild(FAKE, { kind: 'die-with-real-group', args: [] }, { deadlineMs: 10_000, killGroup }),
    /exited without an answer/,
  )
  assert.ok(Number.isInteger(reported), 'the child reported its browser pid')
  // SIGKILL delivery is asynchronous; give the kernel a moment.
  for (let i = 0; i < 50 && alive(reported); i++) await new Promise((r) => setTimeout(r, 20))
  assert.equal(alive(reported), false, 'the orphaned "browser" must be dead')
})

test('the default killGroup tolerates a group that is already gone', async () => {
  // No injected killGroup: the real default must swallow ESRCH, not reject differently.
  await assert.rejects(
    runInChild(FAKE, { kind: 'die', args: [2147483000] }, { deadlineMs: 10_000 }),
    /exited without an answer/,
  )
})

test('a child that answers but will not exit is killed, and the answer still stands', async () => {
  const r = await runInChild(FAKE, { kind: 'answer-then-linger', args: [] }, { deadlineMs: 20_000 })
  assert.equal(r, 'late')
})

test('killLiveJobs takes down a running job and its chrome group (the drain\'s forced exit)', async () => {
  const { killed, killGroup } = recorder()
  const pending = runInChild(FAKE, { kind: 'hang', args: [464646] }, { deadlineMs: 30_000, killGroup })
  await new Promise((r) => setTimeout(r, 300)) // let it start and report its "chrome"
  const started = Date.now()
  killLiveJobs()
  await assert.rejects(pending, /killed because the runner is shutting down/)
  assert.ok(Date.now() - started < 2_000, 'must not wait for the 30 s deadline')
  assert.deepEqual(killed, [464646])
})

test('a finished job is no longer killable (killLiveJobs leaves nothing to do)', async () => {
  const { killed, killGroup } = recorder()
  await runInChild(FAKE, { kind: 'ok-with-chrome', args: [474747] }, { deadlineMs: 10_000, killGroup })
  killLiveJobs()
  assert.deepEqual(killed, [], 'a completed job must not be killed after the fact')
})

test('the supervisor keeps nothing per finished job (no slow leak in the server)', async () => {
  for (const kind of ['ok', 'fail', 'die']) {
    await runInChild(FAKE, { kind, args: [484848] }, { deadlineMs: 10_000, killGroup: () => {} }).catch(() => {})
  }
  assert.equal(liveJobCount(), 0)
})
