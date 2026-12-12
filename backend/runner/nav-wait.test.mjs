import test from 'node:test'
import assert from 'node:assert/strict'
import { withTimeout, navigateAndWaitForLoad } from './nav-wait.mjs'

// The bug this guards against only shows up as a PROCESS-LEVEL event, not a
// rejected promise the caller can await — that is exactly what made it reach
// production. So every test here installs its own 'unhandledRejection'
// listener around the call under test, the same way a real unhandled
// rejection would otherwise surface, and asserts on what it captured.
async function unhandledRejectionsDuring(fn) {
  const caught = []
  const onUnhandled = (err) => caught.push(err)
  process.on('unhandledRejection', onUnhandled)
  try {
    await fn()
  } finally {
    process.off('unhandledRejection', onUnhandled)
  }
  return caught
}

// A waiter that behaves like the real cdp.waitForEvent: it only settles when
// its own timer fires (the event this fixture is for never arrives), using
// the REAL withTimeout so the rejection timing matches production exactly.
function cdpThatNeverFiresLoad(navigate) {
  return {
    send: async (method, params) => {
      if (method !== 'Page.navigate') throw new Error(`unexpected cdp.send ${method}`)
      return navigate(params)
    },
    waitForEvent: (method, ms) => withTimeout(new Promise(() => {}), ms, `cdp event ${method}`),
  }
}

test('a navigation that answers with errorText throws, and the load waiter never surfaces as an unhandled rejection', async () => {
  const cdp = cdpThatNeverFiresLoad(() => ({ errorText: 'net::ERR_NAME_NOT_RESOLVED' }))
  const caught = await unhandledRejectionsDuring(async () => {
    await assert.rejects(
      navigateAndWaitForLoad(cdp, 'https://example.invalid', { loadEventTimeoutMs: 30, errorPrefix: 'capture' }),
      /capture: navigation failed: net::ERR_NAME_NOT_RESOLVED/,
    )
    // The waiter's own timer fires ~30ms after it was armed. Give it well past
    // that before checking what, if anything, went unhandled.
    await new Promise((resolve) => setTimeout(resolve, 150))
  })
  assert.deepEqual(caught, [], 'the load-event waiter rejected with no handler attached')
})

test('a Page.navigate call that itself rejects (socket closed) has the same guarantee', async () => {
  const cdp = cdpThatNeverFiresLoad(() => {
    throw new Error('cdp websocket closed')
  })
  const caught = await unhandledRejectionsDuring(async () => {
    await assert.rejects(
      navigateAndWaitForLoad(cdp, 'https://example.invalid', { loadEventTimeoutMs: 30, errorPrefix: 'pdf' }),
      /cdp websocket closed/,
    )
    await new Promise((resolve) => setTimeout(resolve, 150))
  })
  assert.deepEqual(caught, [], 'the load-event waiter rejected with no handler attached')
})

test('a load event that never fires within the timeout is tolerated, not thrown — a successful navigation still resolves', async () => {
  // "Whatever rendered is the honest state": a slow third party holding the
  // load event open must not fail the run. loadEventTimeoutMs is short here
  // only so the test does not wait out the real 30s budget.
  const cdp = cdpThatNeverFiresLoad(() => ({ frameId: 'frame-1' }))
  const caught = await unhandledRejectionsDuring(async () => {
    const nav = await navigateAndWaitForLoad(cdp, 'https://example.com', { loadEventTimeoutMs: 30, errorPrefix: 'capture' })
    assert.equal(nav.frameId, 'frame-1')
    // Give the (already-handled) waiter's timer time to actually fire before
    // the process-level listener comes off.
    await new Promise((resolve) => setTimeout(resolve, 80))
  })
  assert.deepEqual(caught, [], 'a tolerated, never-firing load event must never surface as an unhandled rejection either')
})

test('a successful navigation whose load event fires promptly resolves with the nav result', async () => {
  const cdp = {
    send: async (method) => {
      if (method !== 'Page.navigate') throw new Error(`unexpected cdp.send ${method}`)
      return { frameId: 'frame-2' }
    },
    waitForEvent: () => Promise.resolve({}), // the event arrives immediately
  }
  const nav = await navigateAndWaitForLoad(cdp, 'https://example.com', { loadEventTimeoutMs: 1000, errorPrefix: 'capture' })
  assert.equal(nav.frameId, 'frame-2')
})

test('onNavigated runs as soon as Page.navigate answers, before the load wait ends', async () => {
  // The callers record the main frame id here; a Document response that lands
  // while the load event is still pending must already see it.
  const order = []
  let fireLoad
  const cdp = {
    send: async (method) => {
      if (method !== 'Page.navigate') throw new Error(`unexpected cdp.send ${method}`)
      return { frameId: 'frame-3' }
    },
    waitForEvent: () => new Promise((resolve) => { fireLoad = () => { order.push('load'); resolve({}) } }),
  }
  const done = navigateAndWaitForLoad(cdp, 'https://example.com', {
    loadEventTimeoutMs: 1000,
    errorPrefix: 'capture',
    onNavigated: (nav) => order.push(`navigated:${nav.frameId}`),
  })
  await new Promise((resolve) => setTimeout(resolve, 20))
  assert.deepEqual(order, ['navigated:frame-3'], 'onNavigated must run before the load event is awaited')
  fireLoad()
  await done
  assert.deepEqual(order, ['navigated:frame-3', 'load'])
})

test('onNavigated is not called when the navigation fails', async () => {
  let called = false
  const cdp = cdpThatNeverFiresLoad(() => ({ errorText: 'net::ERR_CONNECTION_REFUSED' }))
  await assert.rejects(
    navigateAndWaitForLoad(cdp, 'https://example.invalid', { loadEventTimeoutMs: 30, errorPrefix: 'capture', onNavigated: () => { called = true } }),
    /navigation failed/,
  )
  await new Promise((resolve) => setTimeout(resolve, 80))
  assert.equal(called, false)
})
