// ---------------------------------------------------------------------------
// "Has the caller gone?" for an in-flight request.
//
// 🔴 THE OBVIOUS SIGNAL IS THE WRONG ONE, and it fails SILENTLY in the direction
// that looks fine. `req.on('close')` on a fully-consumed request has ALREADY
// fired by the time the handler finishes reading the body — Node closes the
// request stream at end-of-body — so a listener attached afterwards never fires
// at all. Not when the body is read, and not later when the caller actually
// disconnects.
//
// Measured, both directions, before writing this:
//
//   listener            healthy request   caller aborted mid-flight
//   req.on('close')     false             false      <- inert, never fires
//   req.on('aborted')   false             false      <- deprecated, also silent
//   res.on('close')     false             TRUE       <- the one that works
//
// So the first version of this guard was dead code that read exactly like a
// working guard: it never wrongly skipped a run, which is the reassuring half,
// and it never correctly skipped one either.
//
// It lives in its own module so that table can be a TEST rather than a comment.
// ---------------------------------------------------------------------------

/**
 * Watch a request/response pair for the caller disappearing.
 *
 * @param {import('node:http').ServerResponse} res
 * @returns {() => boolean} true once the connection closed with no response sent
 */
export function watchForAbandon(res) {
  let gone = false
  res.on('close', () => {
    // `writableEnded` is the discriminator: on a healthy request 'close' also
    // fires, but only AFTER the response has been written. Without this check
    // every completed request would mark itself abandoned.
    if (!res.writableEnded) gone = true
  })
  return () => gone
}
