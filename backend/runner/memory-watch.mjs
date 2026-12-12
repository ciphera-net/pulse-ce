// The scan's memory line (18-11-2026). Review: an internal note §10, S1.
//
// The container's cgroup has memory.oom.group = 1 (the kubelet sets it on cgroup v2), so when any
// process in the container passes the memory limit, the kernel kills EVERY process in it together:
// Chrome's renderer, the runner's server and tini. Measured on production: a page that allocated
// 256 MB a tick had the whole container OOMKilled within three seconds of its load, failing the
// scans queued behind it and paging the operator. The renderer alone never dies here.
//
// So while a scan runs, its job process reads the container's usage every MEMORY_POLL_MS and kills
// the scan's Chrome at MEMORY_SHARE of the limit; the scan then answers with what it read so far and
// MEMORY_ERROR. The heaviest real homepage measured (18-11-2026, four tracker-heavy news sites) took
// the whole container to 540 MiB of its 2 GiB, so the line (about 1.2 GiB) is more than twice
// that, and still 800 MiB below the limit: a page touching memory at several GB a second gains at
// most a few hundred MB between two reads.

import { readFileSync } from 'node:fs'
import { finishEvidence } from './scan-page.mjs'

export const MEMORY_SHARE = 0.6
export const MEMORY_POLL_MS = 50
export const CGROUP_MEMORY = { current: '/sys/fs/cgroup/memory.current', max: '/sys/fs/cgroup/memory.max' }

// pulse-backend reads a page error as a code (internal/sitescan LoadErrorCode); this text matches
// none of its words, so it reads as "other" and the website says the homepage could not be opened.
// Never put "exceeded", "timeout" or a net:: error name in it: those would change the code.
export const MEMORY_ERROR = 'scan: the page used more memory than a scan allows'

const whole = (text) => {
  const s = String(text ?? '').trim()
  if (!/^\d+$/.test(s)) return null
  const n = Number(s)
  return Number.isSafeInteger(n) ? n : null
}

/** The usage (bytes) at which a scan's Chrome is killed, from memory.max's text; null when there is no limit. */
export function memoryCeiling(maxText, share = MEMORY_SHARE) {
  const max = whole(maxText) // "max" (no limit), empty or garbled text all read as no limit
  if (max === null || max <= 0) return null
  return Math.floor(max * share)
}

/** Whether memory.current's text is at or over the ceiling. Unreadable text is not over. */
export function overCeiling(currentText, ceiling) {
  if (ceiling === null) return false
  const current = whole(currentText)
  return current !== null && current >= ceiling
}

/**
 * Starts the watch. onTrip(ceiling, currentBytes) runs once, the first time usage reaches the
 * ceiling. Without a readable limit (no cgroup v2, a local run) nothing is watched: available()
 * says so, and the server says so once at boot.
 */
export function watchMemory(onTrip, { paths = CGROUP_MEMORY, pollMs = MEMORY_POLL_MS, read = readFileSync } = {}) {
  let ceiling = null
  try {
    ceiling = memoryCeiling(read(paths.max, 'utf8'))
  } catch {
    ceiling = null
  }
  if (ceiling === null) return { available: () => false, tripped: () => false, stop: () => {} }
  let hit = false
  const timer = setInterval(() => {
    let text
    try {
      text = read(paths.current, 'utf8')
    } catch {
      return
    }
    if (!hit && overCeiling(text, ceiling)) {
      hit = true
      clearInterval(timer)
      onTrip(ceiling, whole(text))
    }
  }, pollMs)
  timer.unref?.()
  return { available: () => true, tripped: () => hit, stop: () => clearInterval(timer) }
}

/**
 * The answer of a scan stopped at the memory line: what was read so far, with the page error saying
 * why. A copy all the way down to the lists, because the abandoned scan flow may still write into
 * `evidence` until its process exits.
 */
export function memoryAnswer(evidence) {
  const out = finishEvidence(evidence)
  return {
    ...out,
    page: { ...out.page, error: MEMORY_ERROR },
    requests: out.requests.map((r) => ({ ...r })),
    cookies: out.cookies.map((c) => ({ ...c })),
    globals: { ...out.globals },
  }
}

/** The ceiling this container would use, for the server's boot line; null when nothing would be watched. */
export function containerCeiling({ paths = CGROUP_MEMORY, read = readFileSync } = {}) {
  try {
    return memoryCeiling(read(paths.max, 'utf8'))
  } catch {
    return null
  }
}
