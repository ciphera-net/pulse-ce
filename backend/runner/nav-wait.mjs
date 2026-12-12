// ---------------------------------------------------------------------------
// Bounded CDP waits, and the orphaned-timer crash they used to hide.
//
// 🔴 ARM THE WAITER'S .catch() AT CREATION, NEVER ON THE AWAIT. A CDP event
// promise only settles when its own timer fires or the event arrives — there
// is no way to cancel it early. If the promise is created, handed to a
// variable, and something on the path to its `.catch()` throws FIRST (a
// `Page.navigate` that answers with an `errorText`, or a `send()` call that
// itself rejects on a dead socket), the `.catch()` line never runs and the
// promise ends up with NO handler ever attached. The timer still fires later;
// when it rejects with nothing listening, Node raises an unhandled rejection
// and the whole process exits — not just the one request. (Measured in
// production, 04-10-2026: lighthouse-runner restarting with exit code 1,
// ~30s after a failed navigation.)
//
// Attaching `.catch(() => {})` in the SAME expression that creates the
// waiter closes this: whatever happens next, the promise already has a
// handler, and awaiting it later just reads the settled (always-resolved)
// value. See nav-wait.test.mjs for the failure this guards against and the
// regression it would reintroduce if the `.catch()` ever moves back onto the
// await.
// ---------------------------------------------------------------------------

/**
 * Races `promise` against a timer, rejecting with `label` if the timer wins.
 * The timer is always cleared, win or lose, so a slow caller never leaves a
 * stray timer running past this call.
 *
 * @param {Promise<any>} promise
 * @param {number} ms
 * @param {string} label
 * @returns {Promise<any>}
 */
export function withTimeout(promise, ms, label) {
  let timer
  const timeout = new Promise((_, reject) => {
    timer = setTimeout(() => reject(new Error(`${label} exceeded ${ms}ms`)), ms)
  })
  return Promise.race([promise, timeout]).finally(() => clearTimeout(timer))
}

/**
 * Navigate to `url` over CDP and wait, best-effort and bounded, for the
 * page's load event — tolerating one that never fires within the timeout
 * ("whatever rendered is the honest state") without ever leaving the
 * waiter's eventual timeout rejection unhandled, however navigation fails.
 *
 * @param {{send: (method: string, params?: object) => Promise<any>, waitForEvent: (method: string, ms: number) => Promise<any>}} cdp
 * @param {string} url
 * `onNavigated(nav)` runs as soon as `Page.navigate` answers without an error,
 * BEFORE the load wait: callers record the main frame's id there, so a
 * Document response that arrives while the load event is pending is matched
 * against the right frame (the order the call sites had before this helper).
 *
 * @param {{loadEventTimeoutMs: number, errorPrefix: string, onNavigated?: (nav: any) => void}} opts
 * @returns {Promise<any>} the Page.navigate result
 */
export async function navigateAndWaitForLoad(cdp, url, { loadEventTimeoutMs, errorPrefix, onNavigated }) {
  // Attached right here, before `send` below has any chance to throw — see
  // the module note above. This is the entire fix.
  const loaded = cdp.waitForEvent('Page.loadEventFired', loadEventTimeoutMs).catch(() => {})
  const nav = await cdp.send('Page.navigate', { url })
  if (nav?.errorText) throw new Error(`${errorPrefix}: navigation failed: ${nav.errorText}`)
  if (onNavigated) onNavigated(nav)
  await loaded
  return nav
}
