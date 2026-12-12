import { test } from 'node:test'
import assert from 'node:assert/strict'
import { createJobQueue } from './job-queue.mjs'

const tick = () => new Promise((r) => setImmediate(r))

function gate() {
  let open
  const p = new Promise((r) => { open = r })
  return { p, open }
}

test('runs one job at a time, in arrival order within a lane', async () => {
  const q = createJobQueue()
  const order = []
  let active = 0
  let maxActive = 0
  const job = (name) => async () => {
    active++
    maxActive = Math.max(maxActive, active)
    order.push(name)
    await tick()
    active--
    return name
  }
  const results = await Promise.all([q.enqueue(job('a')), q.enqueue(job('b')), q.enqueue(job('c'))])
  assert.deepEqual(results, ['a', 'b', 'c'])
  assert.deepEqual(order, ['a', 'b', 'c'])
  assert.equal(maxActive, 1)
})

test('a priority job goes ahead of waiting jobs but never beside the one in flight', async () => {
  const q = createJobQueue()
  const order = []
  const first = gate()
  let active = 0
  let maxActive = 0
  const job = (name, wait) => async () => {
    active++
    maxActive = Math.max(maxActive, active)
    order.push(name)
    if (wait) await wait
    await tick()
    active--
  }
  const all = [
    q.enqueue(job('run-1', first.p)),
    q.enqueue(job('run-2')),
    q.enqueue(job('run-3')),
  ]
  await tick()
  all.push(q.enqueue(job('verify'), { priority: true }))
  await tick()
  // run-1 is still in flight: the check waits for it.
  assert.deepEqual(order, ['run-1'])
  first.open()
  await Promise.all(all)
  assert.deepEqual(order, ['run-1', 'verify', 'run-2', 'run-3'])
  assert.equal(maxActive, 1)
})

test('a failing job settles its own caller and the queue carries on', async () => {
  const q = createJobQueue()
  const bad = q.enqueue(async () => { throw new Error('boom') })
  const sync = q.enqueue(() => { throw new Error('sync boom') })
  const good = q.enqueue(async () => 'ok')
  await assert.rejects(bad, /boom/)
  await assert.rejects(sync, /sync boom/)
  assert.equal(await good, 'ok')
  assert.equal(q.depth, 0)
})

test('depth counts waiting and running jobs', async () => {
  const q = createJobQueue()
  const g = gate()
  const a = q.enqueue(() => g.p)
  const b = q.enqueue(async () => {})
  assert.equal(q.depth, 2)
  g.open()
  await Promise.all([a, b])
  assert.equal(q.depth, 0)
})
