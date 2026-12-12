import { test } from 'node:test'
import assert from 'node:assert/strict'
import { once } from 'node:events'
import http from 'node:http'
import { watchForAbandon } from './abandon.mjs'

// Both directions, against a REAL http server, because the defect this guards
// against was a listener that never fired — and a test with only the negative
// half ("a healthy request is not marked abandoned") passes perfectly for a
// function that always returns false.

// An unref'd timer: a bounded wait that does not keep the test process alive
// after the test has already finished.
const sleep = ms => new Promise(r => setTimeout(r, ms).unref())

/**
 * Drive one request through a server that reads the body, arms the watcher,
 * waits, and then reports what the watcher saw.
 *
 * 🔴 The caller aborts when the SERVER says the watcher is armed, never on a
 * wall-clock timer. The first version aborted 100 ms after fetch() was called,
 * and on a CPU-starved CI pod the first fetch() of a cold process took longer
 * than that to reach the handler: the abort landed before the server had seen
 * the request, the handler never ran, and the test failed on a null result
 * (CI, 21-11-2026). Reproduced locally under CPU contention: 2 of 3 cold runs.
 * Tying the abort to the armed signal makes "mid-flight" true by construction.
 *
 * @param {{abandon?: boolean}} opts
 */
async function probe(opts = {}) {
  let observed = null
  let markArmed
  const armed = new Promise(r => { markArmed = r })
  let markDone
  const done = new Promise(r => { markDone = r })
  const server = http.createServer(async (req, res) => {
    try {
      // Consume the body first — this is what closes the REQUEST stream, and it
      // is the ordering that made the original req.on('close') version inert.
      for await (const _chunk of req) {
        void _chunk
      }
      const abandoned = watchForAbandon(res)
      markArmed()
      if (opts.abandon) {
        // Wait for the connection to close (the observable fact the watcher must
        // report), bounded so a socket that never closes fails the assertion
        // instead of hanging the run. An inert watcher still answers false here.
        await Promise.race([once(res, 'close'), sleep(5000)])
      } else {
        await sleep(300)
      }
      const atRunStart = abandoned()
      if (!res.writableEnded) {
        try {
          res.writeHead(200, { 'Content-Type': 'application/json' })
          res.end('{}')
        } catch {
          // the socket is gone; that is the case under test
        }
      }
      // Read it AGAIN after the response has been sent. A healthy request's
      // socket also closes eventually, so without the writableEnded
      // discriminator the watcher flips to true here — and that state IS
      // consulted in server.mjs whenever a run outlives its own response
      // handling.
      await sleep(200)
      observed = { atRunStart, afterResponse: abandoned() }
    } finally {
      markDone()
    }
  })

  await new Promise(r => server.listen(0, r))
  const port = server.address().port
  const ac = new AbortController()
  if (opts.abandon) armed.then(() => ac.abort())
  try {
    await fetch(`http://127.0.0.1:${port}/run`, {
      method: 'POST',
      body: JSON.stringify({ url: 'https://example.com', strategy: 'mobile' }),
      signal: ac.signal,
    })
  } catch {
    // an aborted fetch throws on the client; the server side is what we assert
  }
  // Let the server handler finish before tearing down (bounded: a handler that
  // never finishes leaves `observed` null, which the tests report by name).
  await Promise.race([done, sleep(10_000)])
  await new Promise(r => server.close(r))
  return observed
}

test('a caller that disconnects mid-flight IS detected', async () => {
  // The half that was silently broken. req.on('close') reports false here.
  const observed = await probe({ abandon: true })
  assert.ok(observed, 'the server handler never completed, so nothing was measured')
  assert.equal(observed.atRunStart, true, 'an abandoned request was not detected; the guard is inert and every queued run still executes for nobody')
})

test('a healthy request is NOT marked abandoned', async () => {
  // The positive control for the assertion above: without it, a watcher that
  // always returns true would pass, and every run would be skipped — a total
  // outage that looks like backpressure.
  const observed = await probe()
  assert.ok(observed, 'the server handler never completed, so nothing was measured')
  assert.equal(observed.atRunStart, false, 'a healthy request was marked abandoned; every run would be skipped')
  // And it STAYS false after the response is sent. A completed request's socket
  // closes too; only `writableEnded` tells that apart from a caller giving up.
  assert.equal(observed.afterResponse, false, 'a COMPLETED request was marked abandoned once its socket closed; the writableEnded discriminator is gone')
})
