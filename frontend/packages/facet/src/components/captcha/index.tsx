'use client'

import { useState, useEffect, useCallback, useId, useRef } from 'react'
import { AnimatePresence, motion, useReducedMotion } from 'framer-motion'
import { SpeakerHigh } from '@phosphor-icons/react'
import { solvePoW } from '../../utils/pow'
import PuzzleChallenge from './PuzzleChallenge'
import VisualChallenge from './VisualChallenge'
import AudioChallenge from './AudioChallenge'
import type { ChallengeResponse, VerifyPayload } from './types'

const DEFAULT_API_URL = 'https://captcha.ciphera.net/api/v1'

/**
 * What the widget is doing, from the consumer's side:
 * - `'working'`: there is nothing for the visitor to do right now (a challenge is being fetched,
 *   solved or verified, or the widget is disabled). A token may still arrive without them.
 * - `'waiting'`: the widget needs the visitor: the tick, a puzzle to solve, or a retry.
 * - `'verified'`: a token has been reported through `onVerify`.
 */
export type CaptchaStatus = 'working' | 'waiting' | 'verified'

export interface CaptchaProps {
  onVerify: (id: string, solution: string, token?: string) => void
  className?: string
  apiUrl?: string
  /** Logo shown in the widget. Defaults to the Ciphera captcha mark served from the CDN. */
  logoUrl?: string
  brandColorClass?: string
  borderColorClass?: string
  action?: string
  onError?: (error: string) => void
  disabled?: boolean
  /**
   * How a proof-of-work check starts. `'click'` (the default) waits for the visitor to tick
   * "I am human". `'auto'` starts it by itself and draws nothing while it runs or once it has
   * passed: the widget shows itself only when the service asks for a puzzle, or when the check
   * failed twice and needs a retry. There is no tick in this mode.
   */
  start?: 'click' | 'auto'
  /**
   * Called with the widget's status on mount and whenever it changes. With `start="auto"` this is
   * how a page learns that an unseen check needs the visitor after all (`'waiting'`), where it
   * would otherwise keep waiting for a token that is not coming by itself.
   */
  onStatusChange?: (status: CaptchaStatus) => void
}

// How often `start="auto"` tries a proof-of-work unattended before it stops and shows its retry.
// A failed answer fetches a fresh challenge; without a bound, a service that keeps refusing would
// be asked for ever with nobody watching.
const AUTO_TRIES = 2

// What the widget says when something goes wrong. Every line is a sentence about the check, and
// none blames the visitor for a step they did not take: a refused answer may be a puzzle they got
// wrong, or a proof-of-work that had expired before they ticked the box.
const MSG = {
  /** 429 on a challenge request: the service limits requests per address, per minute. */
  rate: 'This network has sent too many requests. Please wait a moment.',
  /** The challenge request never got an answer. */
  offline: 'The security check did not load. Check your connection.',
  /** The challenge request got an answer that is no challenge. */
  load: 'The security check did not load.',
  /** The service refused an answer. */
  refused: 'The security check did not pass. Try again.',
  /** The check broke off: the solver failed, the service's answer could not be read, or
   *  `start="auto"` has spent its unattended tries. */
  unfinished: 'The security check did not finish.',
  /** The answer could not be sent. */
  cutOff: 'The security check did not finish. Check your connection.',
} as const

// An error of our own, with one of the sentences above. Anything else a `catch` sees (a rejected
// fetch, most of all) carries the browser's wording, which is never shown.
class CheckError extends Error {}

export default function Captcha({
  onVerify,
  className = '',
  apiUrl,
  logoUrl = 'https://cdn.ciphera.net/id/captcha_icon_no_margins.png',
  brandColorClass = 'text-brand-orange focus:ring-brand-orange',
  borderColorClass = 'border-brand-orange',
  action,
  onError,
  disabled = false,
  start = 'click',
  onStatusChange,
}: CaptchaProps) {
  const auto = start === 'auto'
  const [loading, setLoading] = useState(true)
  // The last challenge request failed. `start="auto"` reads it: a failed reload keeps the previous
  // challenge in state, so "no challenge" alone would not say that the widget has stopped.
  const [loadFailed, setLoadFailed] = useState(false)
  const [verifying, setVerifying] = useState(false)
  const [error, setError] = useState<string | null>(null)
  const [challenge, setChallenge] = useState<ChallengeResponse | null>(null)
  const [verified, setVerified] = useState(false)
  // Success settle beat: ring closes to 100% + checkbox fills for ~180ms
  // before the success panel swaps in (design doc §3, Q3).
  const [settling, setSettling] = useState(false)
  const reducedMotion = useReducedMotion()

  // Counts the challenges that have arrived. `start="auto"` starts each arrival once, and tells
  // them apart by this number, never by the object: two answers of the service can be equal, and
  // React drops a state update that sets the very same object.
  const [challengeSeq, setChallengeSeq] = useState(0)

  // `start="auto"`: the unattended tries of this mount, the arrival the last one was started for
  // (a re-render must not start the same challenge twice), and whether the tries are spent.
  const autoTriesRef = useRef(0)
  const autoStartedForRef = useRef(0)
  const [autoStopped, setAutoStopped] = useState(false)

  const errorId = useId()
  const checkboxId = useId()

  // Consumers should pass `apiUrl` explicitly (typically sourced from a
  // validated env schema like @t3-oss/env-nextjs). Falls back to the prod
  // captcha service if omitted. Previously this had two dead middle
  // branches reading `window.process.env` / `globalThis.process.env`
  // which NEVER existed in browsers (Next.js polyfills `process.env` to
  // an empty object and there's no `window.process` at all). Removed.
  const CAPTCHA_API = apiUrl || DEFAULT_API_URL

  // loadChallenge must stay identity-stable across parent re-renders: it seeds
  // the mount effect below, and consumers pass `onError` as an inline arrow
  // whose identity changes every render. Depending on the prop directly made
  // every keystroke in a surrounding form refetch the challenge — visibly
  // resetting the widget (and wiping a solved state) while burning through the
  // service's per-IP challenge rate limit. Latest callback lives in a ref.
  const onErrorRef = useRef(onError)
  useEffect(() => { onErrorRef.current = onError })

  // ── unmount safety ────────────────────────────────────────────────────────
  //
  // 🔴 EVERY async path here awaits something and then calls setState AND a
  // CONSUMER CALLBACK. Without these controllers the continuation still runs
  // after the component is gone: React drops the setState silently, but
  // `onError` / `onVerify` fire into a consumer that has already navigated
  // away — a real defect, not a lint warning. It also means a mount-effect
  // fetch outlives the component, which is how an unmocked `Captcha` in a
  // jsdom test suite produced `ReferenceError: window is not defined` at
  // file teardown (measured 27-08-2026 from pulse-frontend's
  // share-expiry-reprompt test).
  //
  // Two controllers, not one: challenge-load and verify must not cancel each
  // other. Each new call also supersedes its own predecessor, which fixes a
  // second latent bug — an older in-flight response could previously clobber a
  // newer one, and an older `finally` could clear the newer call's loading
  // state.
  const challengeAbortRef = useRef<AbortController | null>(null)
  const verifyAbortRef = useRef<AbortController | null>(null)
  // The proof-of-work is solved in a worker that takes no signal, so the controllers above cannot
  // see an unmount across it. Without this flag the continuation would send the answer and report
  // a token to a consumer that is gone. `start="auto"` makes that likely: it solves at mount, and
  // a page remounts the widget to get a fresh token.
  const unmountedRef = useRef(false)
  useEffect(() => {
    unmountedRef.current = false
    return () => {
      unmountedRef.current = true
      challengeAbortRef.current?.abort()
      verifyAbortRef.current?.abort()
    }
  }, [])

  const loadChallenge = useCallback(async (type?: string) => {
    challengeAbortRef.current?.abort()
    const ctrl = new AbortController()
    challengeAbortRef.current = ctrl
    setLoading(true)
    setLoadFailed(false)
    setVerified(false)
    try {
      const url = type
        ? `${CAPTCHA_API}/challenge?type=${type}`
        : `${CAPTCHA_API}/challenge`
      const res = await fetch(url, { method: 'POST', signal: ctrl.signal })
      if (!res.ok) throw new CheckError(res.status === 429 ? MSG.rate : MSG.load)
      const data = await res.json()
      if (ctrl.signal.aborted) return
      setChallenge(data)
      setChallengeSeq((n) => n + 1)
    } catch (err) {
      // Superseded or unmounted: stay silent. Surfacing an AbortError as a
      // connection fault would blame the network for a cancellation we caused.
      if (ctrl.signal.aborted) return
      // A fetch that never got an answer rejects with a TypeError in every browser. Only then is
      // the connection named; a service that answered with an error was reached.
      const msg = err instanceof CheckError
        ? err.message
        : err instanceof TypeError
        ? MSG.offline
        : MSG.load
      setLoadFailed(true)
      setError(msg)
      onErrorRef.current?.(msg)
    } finally {
      if (!ctrl.signal.aborted) setLoading(false)
    }
  }, [CAPTCHA_API])

  useEffect(() => {
    loadChallenge()
  }, [loadChallenge])

  const handleSolve = async (payload: VerifyPayload) => {
    if (verifying || disabled) return
    verifyAbortRef.current?.abort()
    const ctrl = new AbortController()
    verifyAbortRef.current = ctrl
    setVerifying(true)
    setError(null)

    try {
      // Minimum UX delay for PoW (a tick that turns green at once feels like nothing was checked).
      // With `start="auto"` nothing is drawn, so there is nothing to pace and the token comes sooner.
      const minDelay = payload.type === 'pow' && !auto
        ? new Promise(resolve => setTimeout(resolve, 1500))
        : Promise.resolve()

      const requestPromise = fetch(`${CAPTCHA_API}/verify`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          ...payload,
          ...(action ? { action } : {}),
        }),
        signal: ctrl.signal,
      })

      const [, res] = await Promise.all([minDelay, requestPromise])
      if (ctrl.signal.aborted) return

      let data: any
      try {
        data = await res.json()
      } catch {
        throw new CheckError(MSG.unfinished)
      }
      if (ctrl.signal.aborted) return

      if (!data.valid) {
        throw new CheckError(MSG.refused)
      }

      // 🔴 The consumer callback is gated too, not just the setState. Firing
      // onVerify into a page that has unmounted is the defect that matters —
      // React would swallow the setState, but the consumer would act on a
      // verification for a form that no longer exists.
      onVerify('', '', data.token)
      setSettling(true)
      await new Promise(resolve => setTimeout(resolve, reducedMotion ? 0 : 180))
      // The settle beat is a timer, not a fetch, so the signal is what catches
      // an unmount across it.
      if (ctrl.signal.aborted) return
      setSettling(false)
      setVerified(true)
    } catch (err: unknown) {
      if (ctrl.signal.aborted) return
      const msg = err instanceof CheckError
        ? err.message
        : err instanceof TypeError
        ? MSG.cutOff
        : MSG.unfinished

      // `start="auto"`: the visitor saw nothing of an unattended proof-of-work, so a refusal of
      // it is no error to show them or to report. The next challenge decides what happens:
      // another unattended try, a puzzle, or the stop once the tries are spent.
      if (!(auto && payload.type === 'pow')) {
        setError(msg)
        onError?.(msg)
      }

      // Request a new challenge — server decides what to send next
      loadChallenge()
    } finally {
      if (!ctrl.signal.aborted) setVerifying(false)
    }
  }

  const handleCheckboxClick = () => {
    if (!challenge || verifying || loading || disabled) return
    if (challenge.type === 'pow') {
      handlePowSolve()
    }
  }

  const handlePowSolve = async () => {
    if (!challenge || challenge.type !== 'pow') return
    setVerifying(true)
    setError(null)

    try {
      const nonce = await solvePoW(challenge.seed, challenge.difficulty)
      // Unmounted while the worker ran: send nothing and report nothing.
      if (unmountedRef.current) return
      await handleSolve({
        type: 'pow',
        seed: challenge.seed,
        nonce,
        difficulty: challenge.difficulty,
        timestamp: challenge.timestamp,
        signature: challenge.signature,
      })
    } catch {
      if (unmountedRef.current) return
      // Unattended (`start="auto"`): nothing to show, as in handleSolve above.
      if (!auto) setError(MSG.unfinished)
      setVerifying(false)
      loadChallenge()
    }
  }

  // `start="auto"`: a proof-of-work that has just arrived is solved without a click. The solver is
  // a new function on every render, so the effect reaches it through a ref and depends only on what
  // decides whether to start.
  const handlePowSolveRef = useRef(handlePowSolve)
  useEffect(() => { handlePowSolveRef.current = handlePowSolve })
  useEffect(() => {
    if (!auto || disabled || loading || verifying || verified) return
    if (!challenge || challenge.type !== 'pow') return
    // Each arrival is handled once, whatever re-runs this effect afterwards. A failed request
    // brings no arrival, so the challenge it leaves in state (spent, or about to expire) is never
    // started again: the widget has stopped and waits for Retry.
    if (autoStartedForRef.current === challengeSeq) return
    autoStartedForRef.current = challengeSeq
    if (autoTriesRef.current >= AUTO_TRIES) {
      // Reported once, here, where the visitor first sees an error. The refusals before it were
      // silent (handleSolve).
      setAutoStopped(true)
      setError(MSG.unfinished)
      onErrorRef.current?.(MSG.unfinished)
      return
    }
    autoTriesRef.current += 1
    void handlePowSolveRef.current()
  }, [auto, disabled, loading, verifying, verified, challenge, challengeSeq])

  // Retry after a failed load, or after the unattended tries are spent: the count starts again.
  const retry = () => {
    autoTriesRef.current = 0
    setAutoStopped(false)
    setError(null)
    loadChallenge()
  }

  const handleKeyDown = (e: React.KeyboardEvent) => {
    if (e.key === 'Enter') handleCheckboxClick()
  }

  const requestAudio = () => {
    setError(null)
    loadChallenge('audio')
  }

  const isBusy = loading || verifying
  const isInteractive = challenge && challenge.type !== 'pow'
  const isCheckboxDisabled = disabled || isBusy || !challenge || (isInteractive && !verifying)

  const statusLabel = loading
    ? 'Loading...'
    : verifying
    ? 'Verifying...'
    : isInteractive
    ? 'Complete the challenge'
    : auto
    ? 'Security check'
    : 'I am human'

  // `start="auto"` has stopped and needs the visitor's Retry: a challenge request failed, or the
  // unattended tries are spent.
  const autoNeedsRetry = auto && (loadFailed || autoStopped)

  // The status a consumer is told (CaptchaStatus). `settling` counts as verified: the token has
  // been reported by then. A disabled widget asks nothing of the visitor.
  const status: CaptchaStatus = verified || settling
    ? 'verified'
    : isBusy || disabled
    ? 'working'
    : auto && !isInteractive && !autoNeedsRetry
    ? 'working'
    : 'waiting'
  const onStatusChangeRef = useRef(onStatusChange)
  useEffect(() => { onStatusChangeRef.current = onStatusChange })
  useEffect(() => { onStatusChangeRef.current?.(status) }, [status])

  // `start="auto"`: while the check runs unattended, and once it has passed, there is nothing for
  // the visitor to do, so nothing is drawn. A line for screen readers says what is going on. The
  // widget appears when the service wants a puzzle solved, or when it needs a retry.
  if (auto && (verified || (!isInteractive && !autoNeedsRetry))) {
    return (
      <span className="sr-only" role="status" aria-live="polite" data-testid="captcha-auto-status">
        {verified ? 'Security check passed' : disabled ? '' : 'Security check running'}
      </span>
    )
  }

  if (verified) {
    return (
      <motion.div
        initial={{ opacity: 0, scale: 0.95 }}
        animate={{ opacity: 1, scale: 1 }}
        role="group"
        aria-label="Security verification"
        className={`p-4 bg-card border border-border rounded-none flex items-center justify-between ${className}`}
      >
        <div className="flex items-center gap-3">
          <div className="w-6 h-6 rounded-none bg-brand-orange flex items-center justify-center">
            <motion.svg
              className="w-4 h-4 text-white"
              fill="none"
              viewBox="0 0 24 24"
              stroke="currentColor"
              aria-hidden="true"
            >
              <motion.path
                initial={{ pathLength: 0 }}
                animate={{ pathLength: 1 }}
                transition={{ duration: 0.3, delay: 0.1 }}
                strokeLinecap="round"
                strokeLinejoin="round"
                strokeWidth={3}
                d="M5 13l4 4L19 7"
              />
            </motion.svg>
          </div>
          <span className="text-sm font-medium text-foreground">
            Verified human
          </span>
        </div>
        <div className="text-[11px] text-muted-foreground flex flex-col items-end border-l border-border pl-2 ml-1">
          <div className="flex items-center gap-1.5 opacity-90">
            <img
              src={logoUrl}
              alt="Ciphera Captcha"
              className="h-6 w-auto object-contain"
            />
            <div className="flex flex-col leading-none">
              <span className="text-[9px] leading-tight">Secured by</span>
              <span className="font-bold text-foreground text-[11px] leading-tight">Captcha</span>
            </div>
          </div>
        </div>
      </motion.div>
    )
  }

  return (
    <div
      role="group"
      aria-label="Security verification"
      aria-busy={isBusy}
      className={`relative bg-card border border-border rounded-none overflow-hidden ${className}`}
    >
      {/* Verifying border draw — 0→90% over the 1.5s minimum window, creep to
          96% while verification continues, close to 100% during the settle
          beat. Static dashed ring under reduced motion. */}
      <AnimatePresence>
        {(verifying || settling) && (
          <motion.svg
            key="verify-ring"
            data-testid="captcha-verify-ring"
            aria-hidden="true"
            focusable="false"
            className={`pointer-events-none absolute inset-0 h-full w-full ${brandColorClass}`}
            fill="none"
            stroke="currentColor"
            strokeWidth={2}
            initial={{ opacity: 0 }}
            animate={{ opacity: 1 }}
            // Exit only plays on the error path — on success, settling/verified flip within the same commit, so AnimatePresence never defers removal; the success panel's own fade covers that transition.
            exit={{ opacity: 0, transition: { duration: 0.15 } }}
          >
            {reducedMotion ? (
              <rect
                x="1"
                y="1"
                width="calc(100% - 2px)"
                height="calc(100% - 2px)"
                strokeDasharray="3 3"
                opacity="0.7"
              />
            ) : (
              <motion.rect
                x="1"
                y="1"
                width="calc(100% - 2px)"
                height="calc(100% - 2px)"
                strokeLinecap="butt"
                initial={{ pathLength: 0 }}
                animate={settling ? { pathLength: 1 } : { pathLength: [0, 0.9, 0.96] }}
                transition={settling
                  ? { duration: 0.15, ease: 'easeOut' }
                  : { duration: 7.5, times: [0, 0.2, 1], ease: ['easeOut', 'linear'] }}
              />
            )}
          </motion.svg>
        )}
      </AnimatePresence>

      {/* Header row: checkbox + branding */}
      <div className="flex items-center justify-between p-4">
        <div className="flex items-center gap-3">
          {/* The tick belongs to `start="click"`. With `start="auto"` the label names the state and starts nothing. */}
          {!auto && (
            <div className="relative flex items-center justify-center">
              <input
                id={checkboxId}
                type="checkbox"
                checked={settling}
                onChange={handleCheckboxClick}
                disabled={!!isCheckboxDisabled}
                aria-label="Verify you are human"
                aria-describedby={error ? errorId : undefined}
                className={`w-6 h-6 rounded-none border-border bg-card ${brandColorClass} ${borderColorClass} cursor-pointer disabled:opacity-50 disabled:cursor-default focus:outline-none focus:ring-2 focus:ring-offset-1 transition-colors duration-200`}
              />
            </div>
          )}
          <span
            role={isInteractive || auto ? undefined : 'button'}
            tabIndex={auto ? undefined : isCheckboxDisabled ? -1 : 0}
            onKeyDown={!isInteractive && !auto ? handleKeyDown : undefined}
            onClick={!isInteractive && !auto ? handleCheckboxClick : undefined}
            className={`text-sm font-medium text-foreground rounded-none transition-colors duration-200 ${
              isCheckboxDisabled || isInteractive || auto ? 'cursor-default' : 'cursor-pointer'
            }`}
          >
            {statusLabel}
          </span>
        </div>
        <div className="flex items-center gap-2">
          {challenge && challenge.type !== 'audio' && !loading && (
            <button
              type="button"
              onClick={requestAudio}
              disabled={disabled || verifying}
              className="p-1.5 text-muted-foreground hover:text-foreground rounded-none transition-colors duration-200 hover:bg-muted disabled:opacity-50"
              title="Switch to audio challenge"
              aria-label="Switch to audio challenge"
            >
              <SpeakerHigh size={16} weight="regular" />
            </button>
          )}
          <div className="text-[11px] text-muted-foreground flex flex-col items-end border-l border-border pl-2 ml-1">
            <div className="flex items-center gap-1.5 opacity-90">
              <img
                src={logoUrl}
                alt="Ciphera Captcha"
                className="h-6 w-auto object-contain"
              />
              <div className="flex flex-col leading-none">
                <span className="text-[9px] leading-tight">Secured by</span>
                <span className="font-bold text-foreground text-[11px] leading-tight">Captcha</span>
              </div>
            </div>
          </div>
        </div>
      </div>

      {/* Interactive challenge area */}
      <AnimatePresence>
        {isInteractive && !verifying && (
          <motion.div
            initial={{ height: 0, opacity: 0 }}
            animate={{ height: 'auto', opacity: 1 }}
            exit={{ height: 0, opacity: 0 }}
            transition={{ duration: 0.25, ease: 'easeInOut' }}
            className="overflow-hidden"
          >
            <div className="px-4 pb-4 pt-1">
              <div className="border-t border-border pt-3">
                {challenge.type === 'puzzle' && (
                  <PuzzleChallenge
                    challenge={challenge}
                    onSolve={handleSolve}
                    disabled={disabled}
                  />
                )}
                {challenge.type === 'visual' && (
                  <VisualChallenge
                    challenge={challenge}
                    onSolve={handleSolve}
                    apiUrl={CAPTCHA_API}
                    disabled={disabled}
                  />
                )}
                {challenge.type === 'audio' && (
                  <AudioChallenge
                    challenge={challenge}
                    onSolve={handleSolve}
                    disabled={disabled}
                  />
                )}
              </div>
            </div>
          </motion.div>
        )}
      </AnimatePresence>

      {/* Error display */}
      <AnimatePresence>
        {error && (
          <motion.div
            initial={{ height: 0, opacity: 0 }}
            animate={{ height: 'auto', opacity: 1 }}
            exit={{ height: 0, opacity: 0 }}
            className="overflow-hidden"
            aria-live="polite"
            aria-atomic="true"
          >
            <div className="px-4 pb-3">
              <p id={errorId} className="text-xs text-red-500">
                {error}
              </p>
              {/* Initial-load failure leaves challenge null and the checkbox
                  permanently disabled — offer recovery instead of a dead end. The
                  same button restarts `start="auto"` after a failed request or
                  once its tries are spent. */}
              {(!challenge || autoNeedsRetry) && (
                <button
                  type="button"
                  onClick={retry}
                  className="mt-1 text-xs text-muted-foreground underline underline-offset-2 hover:text-foreground"
                >
                  Retry
                </button>
              )}
            </div>
          </motion.div>
        )}
      </AnimatePresence>
    </div>
  )
}
