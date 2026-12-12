import { renderHook } from '@testing-library/react'
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'

// The single-flight guard inside the hook is a MODULE-GLOBAL promise, so tests
// must not share it — a fresh import per test gives each its own. (This mirrors
// the production reality that the guard is per-tab: one module instance.)
async function freshHook() {
  vi.resetModules()
  const mod = await import('./useSessionRefresh')
  return mod.useSessionRefresh
}

// The two behaviours that carry the 20-08 + 25-08 session-loss fixes:
//   1. refreshDetailed preserves the transient/definitive distinction, so a
//      caller can tell a dead session from an unreachable server and NOT wipe
//      local state on a network blip.
//   2. the 30s deadline ABORTS the request it abandons, so a slow-but-alive
//      refresh cannot rotate the token server-side after we gave up on it.

describe('useSessionRefresh.refreshDetailed', () => {
  beforeEach(() => {
    vi.useFakeTimers()
    localStorage.clear()
  })
  afterEach(() => {
    vi.runOnlyPendingTimers()
    vi.useRealTimers()
  })

  it('returns ok on a successful refresh', async () => {
    const useSessionRefresh = await freshHook()
    const onRefresh = vi.fn(async () => ({ ok: true }))
    const { result } = renderHook(() =>
      useSessionRefresh({ isAuthenticated: true, onRefresh }),
    )
    await expect(result.current.refreshDetailed()).resolves.toEqual({ ok: true, transient: false })
    expect(onRefresh).toHaveBeenCalledTimes(1)
  })

  it('does NOT retry a definitive rejection, and reports it as non-transient', async () => {
    const useSessionRefresh = await freshHook()
    const onRefresh = vi.fn(async () => ({ ok: false, transient: false }))
    const { result } = renderHook(() =>
      useSessionRefresh({ isAuthenticated: true, onRefresh }),
    )
    await expect(result.current.refreshDetailed()).resolves.toEqual({ ok: false, transient: false })
    // A 401 is not retried — asking again will not change the answer.
    expect(onRefresh).toHaveBeenCalledTimes(1)
  })

  it('retries a transient failure and preserves transient=true', async () => {
    const useSessionRefresh = await freshHook()
    const onRefresh = vi.fn(async () => ({ ok: false, transient: true }))
    const { result } = renderHook(() =>
      useSessionRefresh({ isAuthenticated: true, onRefresh }),
    )
    const p = result.current.refreshDetailed()
    // Drive the retry backoff timers.
    await vi.advanceTimersByTimeAsync(5_000)
    await expect(p).resolves.toEqual({ ok: false, transient: true })
    expect(onRefresh.mock.calls.length).toBeGreaterThan(1) // it retried
  })

  it('passes an AbortSignal to onRefresh and ABORTS it when the 30s deadline fires', async () => {
    let capturedSignal: AbortSignal | undefined
    let abortedAtResolve = false
    // A refresh that never settles until its signal aborts — the wake-time
    // black-holed request the deadline exists to cut.
    const useSessionRefresh = await freshHook()
    const onRefresh = vi.fn((signal?: AbortSignal) => {
      capturedSignal = signal
      return new Promise<{ ok: boolean }>((resolve) => {
        signal?.addEventListener('abort', () => {
          abortedAtResolve = true
          resolve({ ok: false })
        })
      })
    })
    const { result } = renderHook(() =>
      useSessionRefresh({ isAuthenticated: true, onRefresh }),
    )
    const p = result.current.refreshDetailed()
    expect(capturedSignal).toBeInstanceOf(AbortSignal)
    expect(capturedSignal!.aborted).toBe(false)

    // Cross the 30s deadline.
    await vi.advanceTimersByTimeAsync(30_000)
    const outcome = await p

    expect(capturedSignal!.aborted).toBe(true) // the request was cancelled, not left in flight
    expect(abortedAtResolve).toBe(true)
    expect(outcome).toEqual({ ok: false, transient: true }) // a timed-out refresh is transient, never a verdict
  })
})
