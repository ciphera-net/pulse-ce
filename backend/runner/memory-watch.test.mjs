import { test } from 'node:test'
import assert from 'node:assert/strict'
import { readFileSync } from 'node:fs'
import {
  MEMORY_SHARE, MEMORY_POLL_MS, MEMORY_ERROR, CGROUP_MEMORY, memoryCeiling, overCeiling, watchMemory, containerCeiling,
  memoryAnswer,
} from './memory-watch.mjs'
import { newEvidence, addRequest } from './scan-page.mjs'

const GiB = 1024 ** 3
const sleep = (ms) => new Promise((r) => setTimeout(r, ms))

test('the line sits at 60 % of the container limit, read every 50 ms (review §10, S1)', () => {
  assert.equal(MEMORY_SHARE, 0.6)
  assert.equal(MEMORY_POLL_MS, 50)
  assert.deepEqual(CGROUP_MEMORY, { current: '/sys/fs/cgroup/memory.current', max: '/sys/fs/cgroup/memory.max' })
  assert.equal(memoryCeiling(`${2 * GiB}\n`), Math.floor(2 * GiB * 0.6))
  // The heaviest real homepage measured (540 MiB of the whole container) is well under it.
  assert.ok(memoryCeiling(String(2 * GiB)) > 2 * 540 * 1024 ** 2)
})

test('no readable limit is no line', () => {
  for (const text of ['max\n', '', '  ', 'abc', '-5', '0', '1.5e9', '99999999999999999999', null, undefined]) {
    assert.equal(memoryCeiling(text), null, `memory.max ${JSON.stringify(text)}`)
  }
})

test('over the line is at or above the ceiling; unreadable usage is not over', () => {
  const ceiling = memoryCeiling(String(2 * GiB))
  assert.equal(overCeiling(String(ceiling), ceiling), true)
  assert.equal(overCeiling(`${ceiling + 1}\n`, ceiling), true)
  assert.equal(overCeiling(String(ceiling - 1), ceiling), false)
  assert.equal(overCeiling('garbled', ceiling), false)
  assert.equal(overCeiling(String(10 * GiB), null), false)
})

// A fake cgroup: the watch reads through `read`, so the loop itself is what is tested.
function fakeCgroup(max, current) {
  const files = { [CGROUP_MEMORY.max]: max, [CGROUP_MEMORY.current]: current }
  return {
    files,
    read: (path) => {
      if (!(path in files)) throw Object.assign(new Error('ENOENT'), { code: 'ENOENT' })
      return files[path]
    },
  }
}

test('the watch trips once, when usage reaches the line, and reports the usage', async () => {
  const cg = fakeCgroup(String(2 * GiB), String(300 * 1024 ** 2))
  const trips = []
  const watch = watchMemory((ceiling, current) => trips.push({ ceiling, current }), { read: cg.read, pollMs: 5 })
  try {
    assert.equal(watch.available(), true)
    await sleep(40)
    assert.equal(watch.tripped(), false)
    assert.equal(trips.length, 0)
    cg.files[CGROUP_MEMORY.current] = String(1300 * 1024 ** 2)
    await sleep(40)
    assert.equal(watch.tripped(), true)
    assert.deepEqual(trips, [{ ceiling: Math.floor(2 * GiB * 0.6), current: 1300 * 1024 ** 2 }])
    cg.files[CGROUP_MEMORY.current] = String(1900 * 1024 ** 2)
    await sleep(40)
    assert.equal(trips.length, 1) // once
  } finally {
    watch.stop()
  }
})

test('a stopped watch never trips, and a read error is skipped, not a trip', async () => {
  const cg = fakeCgroup(String(2 * GiB), String(100))
  let trips = 0
  const watch = watchMemory(() => trips++, { read: cg.read, pollMs: 5 })
  delete cg.files[CGROUP_MEMORY.current]
  await sleep(30)
  assert.equal(watch.tripped(), false)
  watch.stop()
  cg.files[CGROUP_MEMORY.current] = String(2 * GiB)
  await sleep(30)
  assert.equal(trips, 0)
})

test('without a limit nothing is watched, and the server can say so', () => {
  const none = fakeCgroup('max\n', String(10 * GiB))
  const watch = watchMemory(() => assert.fail('must not trip'), { read: none.read, pollMs: 5 })
  assert.equal(watch.available(), false)
  assert.equal(watch.tripped(), false)
  watch.stop()
  assert.equal(containerCeiling({ read: none.read }), null)
  assert.equal(containerCeiling({ read: () => { throw new Error('ENOENT') } }), null)
  assert.equal(containerCeiling({ read: fakeCgroup(String(2 * GiB), '0').read }), Math.floor(2 * GiB * 0.6))
})

test('the memory error reads as "other" in pulse-backend, never as a timeout or a refusal', () => {
  // Mirrors internal/sitescan LoadErrorCode's words; TestLoadErrorCode pins the same string there.
  const words = ['EXCEEDED', 'TIMED_OUT', 'TIMEOUT', 'NAME_NOT_RESOLVED', 'NAME_RESOLUTION', 'CERT', 'SSL', 'REFUSED',
    'RESET', 'UNREACHABLE', 'CLOSED', 'BLOCKED']
  for (const w of words) assert.equal(MEMORY_ERROR.toUpperCase().includes(w), false, w)
})

test('every scan runs under the watch, and the line ends the scan at once', () => {
  const src = readFileSync(new URL('./job-child.mjs', import.meta.url), 'utf8')
  const scan = src.slice(src.indexOf('async function runScan('), src.indexOf('// --- the job loop'))
  assert.ok(scan.includes('watchMemory('), 'runScan starts the watch')
  assert.ok(scan.includes('chrome.kill()'), 'the trip kills the scan Chrome')
  assert.ok(scan.includes('reachLine()'), 'the trip settles the line')
  // Measured on production: after the kill, the flow alone ran to its 30 s budget.
  assert.ok(/Promise\.race\(\[flow, atLine/.test(scan), 'the scan races its flow against the line')
  assert.ok(scan.includes('memory.stop()'), 'the watch stops with the scan')
  assert.ok(scan.includes('memoryAnswer(evidence)'), 'a tripped scan answers with the memory error')
})

test('the answer at the line keeps what was read, says why, and is a copy', () => {
  const evidence = newEvidence()
  addRequest(evidence, 'https://example.com/', 'Document')
  addRequest(evidence, 'https://cdn.example.net/app.js', 'Script')
  evidence.page.status = 200
  evidence.page.error = 'net::ERR_ABORTED' // what a navigation cut by the kill records
  const answer = memoryAnswer(evidence)
  assert.equal(answer.page.error, MEMORY_ERROR)
  assert.equal(answer.page.status, 200)
  assert.equal(answer.requests.length, 2)
  assert.equal('seen' in answer, false)
  // The abandoned flow keeps writing; the answer must not move.
  evidence.page.error = 'net::ERR_CONNECTION_CLOSED'
  evidence.requests.push({ host: 'late.example.org', path: '/', type: 'XHR', scheme: 'https' })
  evidence.requests[0].path = '/changed'
  assert.equal(answer.page.error, MEMORY_ERROR)
  assert.equal(answer.requests.length, 2)
  assert.equal(answer.requests[0].path, '/')
})
