// What a runner log line says of a failed job (10-12-2026): its class, never its message. A browser's or Lighthouse's
// error names the page it opened, and the pages are customers' sites and strangers' addresses; the message still goes
// back to pulse-backend in the answer, which stores it where a failure is triaged and logs the class too
// (internal/safelog's RequestCause reads the same words).

/** dns, timeout, memory or other, from an error's message. */
export function failureCause(err) {
  const text = String(err && err.message ? err.message : err).toLowerCase()
  if (/dns lookup|enotfound|eai_again|err_name_not_resolved|err_name_resolution_failed/.test(text)) return 'dns'
  if (/memory line/.test(text)) return 'memory'
  if (/timed? ?out|timed_out|exceeded \d+ ?ms|deadline/.test(text)) return 'timeout'
  return 'other'
}
