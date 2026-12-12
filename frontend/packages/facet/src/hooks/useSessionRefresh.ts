'use client'

import { useState, useEffect, useRef, useCallback } from 'react'

const TOKEN_REFRESHED_KEY = 'ciphera_token_refreshed_at'
const REFRESH_BUFFER_MS = 120_000
const MAX_RETRIES = 3
const RETRY_DELAY_MS = 2_000

/**
 * Backoff for a refresh that could not reach a verdict (network down, 502 while a
 * pod rolls, laptop still waking). Deliberately unbounded in attempts but capped
 * in delay: we have no evidence the session is dead, so the correct behaviour is
 * to keep quietly trying, not to declare it expired.
 */
const TRANSIENT_BACKOFF_MS = [5_000, 15_000, 45_000, 120_000, 300_000]

/**
 * Hard ceiling on one single-flight refresh cycle.
 *
 * 🔴 The in-flight guard below is module-scoped, so if a cycle never settles —
 * an onRefresh that hangs on a fetch with no timeout, a socket black-holed by a
 * dead proxy — every later refresh in this tab returns that same parked promise
 * and the session silently stops refreshing until the page is reloaded. The
 * deadline makes "never settles" impossible: the cycle always resolves, and a
 * timeout resolves as TRANSIENT, because a refresh we could not complete tells
 * us nothing about whether the session is still valid.
 */
const REFRESH_DEADLINE_MS = 30_000

/**
 * What a refresh attempt tells us. A bare boolean stays valid — it means
 * "definitive", which is the safe reading for a caller that cannot distinguish.
 *
 *   { ok: true }                       refreshed
 *   { ok: false, transient: false }    the SERVER rejected the credential (401).
 *                                      Asking again will not help. Session is over.
 *   { ok: false, transient: true }     we never got a verdict — network error, 5xx,
 *                                      timeout. The session may be perfectly fine.
 *
 * 🔴 Collapsing these two failures into one boolean is why "Session expired" used
 * to appear on every network blip and on every deploy that briefly 502'd: three
 * attempts would fail inside four seconds and the modal went up on a session the
 * server had never actually rejected.
 * Audit: an internal note §4 F-G
 */
export type SessionRefreshOutcome = boolean | { ok: boolean; transient?: boolean }

/**
 * The resolved outcome of a refresh cycle, with the transient/definitive
 * distinction preserved. This is what `refreshDetailed` returns; a caller that
 * clears session state must branch on `transient` before doing so.
 */
export interface SessionRefreshResult {
  ok: boolean
  transient: boolean
}

type NormalisedOutcome = SessionRefreshResult

function normalise(result: SessionRefreshOutcome): NormalisedOutcome {
  if (typeof result === 'boolean') return { ok: result, transient: false }
  return { ok: Boolean(result?.ok), transient: Boolean(result?.transient) }
}

let refreshPromise: Promise<NormalisedOutcome> | null = null

interface UseSessionRefreshOptions {
  isAuthenticated: boolean
  sessionDurationMinutes?: number
  /**
   * Perform one refresh attempt. Receives an AbortSignal that fires when the
   * REFRESH_DEADLINE_MS ceiling is hit — a caller that threads it into its
   * fetch lets the hook actually CANCEL a refresh it has given up on, instead
   * of leaving the request in flight. That matters on wake-time networks: a
   * refresh the client abandoned but the server still completes rotates the
   * token server-side and strands the client on the old one (the exact
   * lost-rotation shape). The signal is optional to stay backward-compatible;
   * a caller that ignores it simply gets the old race-without-cancel behaviour.
   */
  onRefresh: (signal?: AbortSignal) => Promise<SessionRefreshOutcome>
  onExpired?: () => void
}

export function useSessionRefresh({
  isAuthenticated,
  sessionDurationMinutes = 15,
  onRefresh,
}: UseSessionRefreshOptions) {
  const [showExpiredModal, setShowExpiredModal] = useState(false)
  const timerRef = useRef<ReturnType<typeof setTimeout> | null>(null)
  const transientAttemptRef = useRef(0)
  const sessionDurationMs = sessionDurationMinutes * 60_000

  const clearTimer = useCallback(() => {
    if (timerRef.current) {
      clearTimeout(timerRef.current)
      timerRef.current = null
    }
  }, [])

  /**
   * Single-flight refresh. Returns the full outcome so callers can tell a dead
   * session from an unreachable server.
   */
  const refreshDetailed = useCallback(async (): Promise<NormalisedOutcome> => {
    if (refreshPromise) return refreshPromise

    // * One controller per cycle. The deadline aborts it so a refresh we have
    // * given up waiting for is actually cancelled, not left in flight to
    // * commit a rotation the client will never receive.
    const controller = new AbortController()

    const attempts = (async (): Promise<NormalisedOutcome> => {
      let last: NormalisedOutcome = { ok: false, transient: false }
      for (let attempt = 0; attempt < MAX_RETRIES; attempt++) {
        try {
          last = normalise(await onRefresh(controller.signal))
          if (last.ok) {
            localStorage.setItem(TOKEN_REFRESHED_KEY, Date.now().toString())
            return last
          }
          // * A definitive rejection does not become acceptance by asking again.
          // * Burning three attempts and four seconds on it only delays the
          // * honest answer and hammers an endpoint that already said no.
          if (!last.transient) return last
        } catch {
          // * A throw is a transport failure, never a verdict about the session.
          last = { ok: false, transient: true }
        }
        // * Once aborted, stop retrying — every further attempt would fire on an
        // * already-cancelled signal and immediately throw.
        if (controller.signal.aborted) return { ok: false, transient: true }
        if (attempt < MAX_RETRIES - 1) {
          await new Promise((r) => setTimeout(r, RETRY_DELAY_MS))
        }
      }
      return last
    })()

    let deadlineTimer: ReturnType<typeof setTimeout> | undefined
    const deadline = new Promise<NormalisedOutcome>((resolve) => {
      deadlineTimer = setTimeout(() => {
        // * Abort the in-flight request BEFORE resolving, so a slow-but-alive
        // * refresh cannot rotate the token server-side after we have already
        // * reported transient failure to the caller.
        controller.abort()
        resolve({ ok: false, transient: true })
      }, REFRESH_DEADLINE_MS)
    })

    refreshPromise = Promise.race([attempts, deadline])

    try {
      return await refreshPromise
    } finally {
      if (deadlineTimer) clearTimeout(deadlineTimer)
      refreshPromise = null
    }
  }, [onRefresh])

  /**
   * Boolean-returning wrapper. The simplest 401-retry handler, where the only
   * question is "can I retry the request". Kept for callers (id-frontend) that
   * do not need to tell a dead session from an unreachable server.
   *
   * 🔴 A caller that WIPES local session state on a false return must use
   * `refreshDetailed` instead: this boolean collapses {ok:false, transient:true}
   * (server unreachable — session may be fine) into the same `false` as a real
   * 401, and acting on that wipes a live session on every network blip.
   */
  const refreshWithMutex = useCallback(async (): Promise<boolean> => {
    const outcome = await refreshDetailed()
    return outcome.ok
  }, [refreshDetailed])

  // * The scheduler and the refresh cycle call each other, so one of them has to
  // * be reached indirectly. A ref is the honest way to break that: it always
  // * holds the CURRENT cycle, where a captured closure would silently pin the
  // * first render's version and keep using a stale onRefresh forever.
  const cycleRef = useRef<() => Promise<boolean>>(async () => false)

  const scheduleRefresh = useCallback(() => {
    clearTimer()
    const refreshedAt = localStorage.getItem(TOKEN_REFRESHED_KEY)
    if (!refreshedAt) return

    const expiresAt = parseInt(refreshedAt, 10) + sessionDurationMs
    const refreshAt = expiresAt - REFRESH_BUFFER_MS
    const delay = Math.max(0, refreshAt - Date.now())

    timerRef.current = setTimeout(() => {
      void cycleRef.current()
    }, delay)
  }, [clearTimer, sessionDurationMs])

  /**
   * One refresh attempt plus whatever follow-up its outcome calls for.
   *
   *   refreshed  → clear any warning, resume the normal schedule
   *   transient  → stay silent, retry on a backoff. We have NO evidence the
   *                session is dead, and a false "Session expired" costs the user
   *                their in-progress work.
   *   definitive → the server rejected the credential. Say so.
   */
  const runRefreshCycle = useCallback(async (): Promise<boolean> => {
    const outcome = await refreshDetailed()

    if (outcome.ok) {
      transientAttemptRef.current = 0
      setShowExpiredModal(false)
      scheduleRefresh()
      return true
    }

    if (outcome.transient) {
      const attempt = transientAttemptRef.current
      const delay = TRANSIENT_BACKOFF_MS[Math.min(attempt, TRANSIENT_BACKOFF_MS.length - 1)]
      transientAttemptRef.current = attempt + 1
      clearTimer()
      timerRef.current = setTimeout(() => {
        void cycleRef.current()
      }, delay)
      return false
    }

    transientAttemptRef.current = 0
    setShowExpiredModal(true)
    return false
  }, [refreshDetailed, scheduleRefresh, clearTimer])

  useEffect(() => {
    cycleRef.current = runRefreshCycle
  }, [runRefreshCycle])

  useEffect(() => {
    if (!isAuthenticated || typeof window === 'undefined') return

    if (!localStorage.getItem(TOKEN_REFRESHED_KEY)) {
      localStorage.setItem(TOKEN_REFRESHED_KEY, Date.now().toString())
    }

    scheduleRefresh()

    const handleVisibilityChange = () => {
      if (document.visibilityState === 'hidden') {
        clearTimer()
        return
      }

      const refreshedAt = localStorage.getItem(TOKEN_REFRESHED_KEY)
      if (!refreshedAt) return

      const elapsed = Date.now() - parseInt(refreshedAt, 10)
      if (elapsed >= sessionDurationMs - REFRESH_BUFFER_MS) {
        void runRefreshCycle()
      } else {
        scheduleRefresh()
      }
    }

    // * Another tab on THIS origin refreshed successfully. Its token is in the
    // * shared cookie jar, so this tab is live again: drop any warning, reset the
    // * transient backoff, and fall back in step with the normal schedule.
    const handleStorage = (e: StorageEvent) => {
      if (e.key === TOKEN_REFRESHED_KEY && e.newValue) {
        transientAttemptRef.current = 0
        setShowExpiredModal(false)
        scheduleRefresh()
      }
    }

    document.addEventListener('visibilitychange', handleVisibilityChange)
    window.addEventListener('storage', handleStorage)

    return () => {
      clearTimer()
      document.removeEventListener('visibilitychange', handleVisibilityChange)
      window.removeEventListener('storage', handleStorage)
    }
  }, [isAuthenticated, sessionDurationMs, scheduleRefresh, runRefreshCycle, clearTimer])

  useEffect(() => {
    if (!isAuthenticated) {
      setShowExpiredModal(false)
      transientAttemptRef.current = 0
      clearTimer()
    }
  }, [isAuthenticated, clearTimer])

  return { showExpiredModal, refreshWithMutex, refreshDetailed }
}
