import { test } from 'node:test'
import assert from 'node:assert/strict'
import { failureCause } from './log-cause.mjs'

// The class a runner log line carries in the place of a failed job's message, from the words the browsers and the
// runner's own guards write. MUTATION CHECK: drop a pattern and its case goes red; return the message and every case
// goes red.
test('a failed job is logged by its class, never its message', () => {
  for (const [message, want] of [
    ['dns lookup failed for shop.secret-site.example: ENOTFOUND', 'dns'],
    ['navigation failed: net::ERR_NAME_NOT_RESOLVED at https://shop.secret-site.example/', 'dns'],
    ['getaddrinfo EAI_AGAIN shop.secret-site.example', 'dns'],
    ['navigation exceeded 30000ms', 'timeout'],
    ['net::ERR_TIMED_OUT at https://shop.secret-site.example/', 'timeout'],
    ['Navigation timeout of 45000 ms exceeded', 'timeout'],
    ['scan went over its memory line (900 MB)', 'memory'],
    ['net::ERR_CERT_DATE_INVALID at https://shop.secret-site.example/', 'other'],
    ['caller disconnected before this run started', 'other'],
  ]) {
    const cause = failureCause(new Error(message))
    assert.equal(cause, want, message)
    assert.equal(cause.includes('secret-site'), false)
  }
  assert.equal(failureCause('a thrown string with no message'), 'other')
})
