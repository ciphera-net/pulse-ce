import { renderHook, act } from '@testing-library/react'
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'

class BroadcastChannelStub {
  static instances: BroadcastChannelStub[] = []
  name: string
  onmessage: ((ev: MessageEvent) => void) | null = null

  constructor(name: string) {
    this.name = name
    BroadcastChannelStub.instances.push(this)
  }

  postMessage(data: unknown) {
    BroadcastChannelStub.instances
      .filter((ch) => ch !== this && ch.name === this.name)
      .forEach((ch) => {
        ch.onmessage?.(new MessageEvent('message', { data }))
      })
  }

  close() {
    BroadcastChannelStub.instances = BroadcastChannelStub.instances.filter(
      (ch) => ch !== this,
    )
  }
}

beforeEach(() => {
  BroadcastChannelStub.instances = []
  // Force-replace the native BroadcastChannel (present in Node/vitest) so the
  // hook and the test sender share the same stub-instance registry.
  vi.stubGlobal('BroadcastChannel', BroadcastChannelStub)
})

afterEach(() => {
  vi.unstubAllGlobals()
})

afterEach(() => {
  vi.restoreAllMocks()
})

import { useSessionSync } from './useSessionSync'

describe('useSessionSync', () => {
  it('returns a broadcast function', () => {
    const { result } = renderHook(() =>
      useSessionSync({ onLogout: vi.fn(), onLogin: vi.fn(), onRefresh: vi.fn() }),
    )
    expect(typeof result.current.broadcast).toBe('function')
  })

  it('fires onLogout when a LOGOUT message is received', async () => {
    const onLogout = vi.fn()
    renderHook(() => useSessionSync({ onLogout }))
    const sender = new BroadcastChannelStub('ciphera_session')
    await act(async () => {
      sender.postMessage({ type: 'LOGOUT' })
    })
    if ('BroadcastChannel' in globalThis) {
      expect(onLogout).toHaveBeenCalledTimes(1)
    }
    sender.close()
  })

  it('fires onLogin with user payload when a LOGIN message is received', async () => {
    const onLogin = vi.fn()
    renderHook(() => useSessionSync({ onLogin }))
    const sender = new BroadcastChannelStub('ciphera_session')
    const user = { id: 'u1', email: 'user@example.com', display_name: 'User' }
    await act(async () => {
      sender.postMessage({ type: 'LOGIN', user })
    })
    if ('BroadcastChannel' in globalThis) {
      expect(onLogin).toHaveBeenCalledWith(user)
    }
    sender.close()
  })

  it('fires onRefresh when a REFRESH message is received', async () => {
    const onRefresh = vi.fn()
    renderHook(() => useSessionSync({ onRefresh }))
    const sender = new BroadcastChannelStub('ciphera_session')
    await act(async () => {
      sender.postMessage({ type: 'REFRESH' })
    })
    if ('BroadcastChannel' in globalThis) {
      expect(onRefresh).toHaveBeenCalledTimes(1)
    }
    sender.close()
  })

  it('ignores malformed messages', async () => {
    const onLogout = vi.fn()
    renderHook(() => useSessionSync({ onLogout }))
    const sender = new BroadcastChannelStub('ciphera_session')
    await act(async () => {
      sender.postMessage(null)
      sender.postMessage('string')
      sender.postMessage({ noType: true })
    })
    expect(onLogout).not.toHaveBeenCalled()
    sender.close()
  })
})

import { useSessionRefresh } from './useSessionRefresh'

describe('useSessionRefresh', () => {
  beforeEach(() => {
    localStorage.clear()
    vi.useFakeTimers()
  })

  afterEach(() => {
    vi.useRealTimers()
    localStorage.clear()
  })

  it('returns showExpiredModal=false initially', () => {
    const onRefresh = vi.fn().mockResolvedValue(true)
    const { result } = renderHook(() =>
      useSessionRefresh({ isAuthenticated: false, onRefresh }),
    )
    expect(result.current.showExpiredModal).toBe(false)
  })

  it('exposes refreshWithMutex as a function', () => {
    const onRefresh = vi.fn().mockResolvedValue(true)
    const { result } = renderHook(() =>
      useSessionRefresh({ isAuthenticated: false, onRefresh }),
    )
    expect(typeof result.current.refreshWithMutex).toBe('function')
  })

  it('refreshWithMutex calls onRefresh and returns true on success', async () => {
    const onRefresh = vi.fn().mockResolvedValue(true)
    const { result } = renderHook(() =>
      useSessionRefresh({ isAuthenticated: true, onRefresh }),
    )
    let ok!: boolean
    await act(async () => {
      ok = await result.current.refreshWithMutex()
    })
    expect(onRefresh).toHaveBeenCalled()
    expect(ok).toBe(true)
  })

  it('refreshWithMutex returns false when onRefresh always fails', async () => {
    const onRefresh = vi.fn().mockResolvedValue(false)
    const { result } = renderHook(() =>
      useSessionRefresh({ isAuthenticated: true, onRefresh }),
    )
    let ok!: boolean
    await act(async () => {
      const p = result.current.refreshWithMutex()
      // Fast-forward through the two 2s inter-retry delays deterministically.
      await vi.advanceTimersByTimeAsync(5000)
      ok = await p
    })
    expect(ok).toBe(false)
  })

  it('resets showExpiredModal to false when isAuthenticated becomes false', async () => {
    const onRefresh = vi.fn().mockResolvedValue(false)
    const { result, rerender } = renderHook(
      ({ isAuthenticated }) => useSessionRefresh({ isAuthenticated, onRefresh }),
      { initialProps: { isAuthenticated: true } },
    )
    rerender({ isAuthenticated: false })
    expect(result.current.showExpiredModal).toBe(false)
  })
})

// ── transient vs definitive refresh failure ────────────────────────────
//
// "Session expired" used to appear on every network blip and on every deploy
// that briefly 502'd, because onRefresh returned a bare boolean and three
// failures inside four seconds raised the modal — on a session the server had
// never actually rejected. These tests pin the distinction.
// Audit: an internal note §4 F-G
describe('useSessionRefresh — transient vs definitive failure', () => {
  beforeEach(() => {
    localStorage.clear()
    vi.useFakeTimers()
  })

  afterEach(() => {
    vi.useRealTimers()
    localStorage.clear()
  })

  it('does NOT retry a definitive rejection — the server already said no', async () => {
    const onRefresh = vi.fn().mockResolvedValue({ ok: false, transient: false })
    const { result } = renderHook(() =>
      useSessionRefresh({ isAuthenticated: true, onRefresh }),
    )
    await act(async () => {
      await result.current.refreshWithMutex()
    })
    expect(onRefresh).toHaveBeenCalledTimes(1)
  })

  it('retries a transient failure up to the attempt cap', async () => {
    const onRefresh = vi.fn().mockResolvedValue({ ok: false, transient: true })
    const { result } = renderHook(() =>
      useSessionRefresh({ isAuthenticated: true, onRefresh }),
    )
    const pending = result.current.refreshWithMutex()
    await act(async () => {
      await vi.advanceTimersByTimeAsync(10_000)
      await pending
    })
    expect(onRefresh).toHaveBeenCalledTimes(3)
  })

  it('treats a thrown error as transient, never as a verdict', async () => {
    const onRefresh = vi.fn().mockRejectedValue(new Error('network down'))
    const { result } = renderHook(() =>
      useSessionRefresh({ isAuthenticated: true, onRefresh }),
    )
    const pending = result.current.refreshWithMutex()
    await act(async () => {
      await vi.advanceTimersByTimeAsync(10_000)
      await pending
    })
    // A throw carries no information about the session, so it must be retried.
    expect(onRefresh).toHaveBeenCalledTimes(3)
    expect(result.current.showExpiredModal).toBe(false)
  })

  it('still accepts a bare boolean, and reads false as definitive', async () => {
    const onRefresh = vi.fn().mockResolvedValue(false)
    const { result } = renderHook(() =>
      useSessionRefresh({ isAuthenticated: true, onRefresh }),
    )
    let ok!: boolean
    await act(async () => {
      ok = await result.current.refreshWithMutex()
    })
    expect(ok).toBe(false)
    // Backwards compatibility: an old caller returning `false` means "definitive",
    // so it must not be retried three times the way a transient failure is.
    expect(onRefresh).toHaveBeenCalledTimes(1)
  })

  it('records the refresh timestamp only on success', async () => {
    const onRefresh = vi.fn().mockResolvedValue({ ok: false, transient: false })
    const { result } = renderHook(() =>
      useSessionRefresh({ isAuthenticated: true, onRefresh }),
    )
    localStorage.removeItem('ciphera_token_refreshed_at')
    await act(async () => {
      await result.current.refreshWithMutex()
    })
    expect(localStorage.getItem('ciphera_token_refreshed_at')).toBeNull()
  })
})

// The modal is only reachable through the scheduled/visibility cycle, not through
// refreshWithMutex — so the tests above, which only called refreshWithMutex, left
// the actual fix uncovered. Found by mutation: forcing every transient failure to
// raise the modal kept the suite green. These drive the real path.
describe('useSessionRefresh — the modal only appears on a real verdict', () => {
  beforeEach(async () => {
    localStorage.clear()
    vi.useFakeTimers()
    // The single-flight guard in the hook is MODULE-level (one refresh in flight
    // per tab, by design). That makes it shared state across tests: a preceding
    // test whose refresh was still sleeping between retries leaves the promise
    // parked, and the next test silently receives that stale outcome instead of
    // running its own. Drain before each case.
    await act(async () => {
      await vi.advanceTimersByTimeAsync(30_000)
    })
  })

  afterEach(() => {
    vi.useRealTimers()
    localStorage.clear()
  })

  /** Make the tab "return to the foreground" with the token due for refresh. */
  async function returnToForegroundWithStaleToken(advanceMs = 10_000) {
    // 14 minutes ago: past the 15m-minus-2m-buffer threshold, so the visibility
    // handler runs a refresh cycle rather than merely rescheduling.
    localStorage.setItem('ciphera_token_refreshed_at', String(Date.now() - 14 * 60_000))
    Object.defineProperty(document, 'visibilityState', {
      configurable: true,
      get: () => 'visible',
    })
    await act(async () => {
      document.dispatchEvent(new Event('visibilitychange'))
      await vi.advanceTimersByTimeAsync(advanceMs)
    })
  }

  it('stays silent when the server could not be reached', async () => {
    const onRefresh = vi.fn().mockResolvedValue({ ok: false, transient: true })
    const { unmount, result } = renderHook(() =>
      useSessionRefresh({ isAuthenticated: true, onRefresh }),
    )
    // 4.5s covers the three attempts (two 2s sleeps) without reaching the 5s
    // backoff, so this test does not leave a refresh cycle in flight. The guard
    // it would otherwise park is module-scoped and would starve the next test.
    await returnToForegroundWithStaleToken(4_500)

    expect(onRefresh).toHaveBeenCalled()
    expect(result.current.showExpiredModal).toBe(false)
    unmount()
  })

  it('raises the modal when the server rejected the credential', async () => {
    const onRefresh = vi.fn().mockResolvedValue({ ok: false, transient: false })
    const { result } = renderHook(() =>
      useSessionRefresh({ isAuthenticated: true, onRefresh }),
    )
    await returnToForegroundWithStaleToken()

    expect(result.current.showExpiredModal).toBe(true)
  })

  it('keeps retrying a transient failure on a backoff, and recovers silently', async () => {
    const onRefresh = vi
      .fn()
      .mockResolvedValueOnce({ ok: false, transient: true })
      .mockResolvedValueOnce({ ok: false, transient: true })
      .mockResolvedValueOnce({ ok: false, transient: true })
      .mockResolvedValue(true)
    const { result } = renderHook(() =>
      useSessionRefresh({ isAuthenticated: true, onRefresh }),
    )
    await returnToForegroundWithStaleToken()
    expect(result.current.showExpiredModal).toBe(false)

    // First backoff step is 5s; by then the server is answering again.
    await act(async () => {
      await vi.advanceTimersByTimeAsync(6_000)
    })

    expect(result.current.showExpiredModal).toBe(false)
    expect(localStorage.getItem('ciphera_token_refreshed_at')).not.toBeNull()
  })

  it('clears the modal when another tab refreshes successfully', async () => {
    const onRefresh = vi.fn().mockResolvedValue({ ok: false, transient: false })
    const { result } = renderHook(() =>
      useSessionRefresh({ isAuthenticated: true, onRefresh }),
    )
    await returnToForegroundWithStaleToken()
    expect(result.current.showExpiredModal).toBe(true)

    await act(async () => {
      window.dispatchEvent(
        new StorageEvent('storage', {
          key: 'ciphera_token_refreshed_at',
          newValue: String(Date.now()),
        }),
      )
    })

    expect(result.current.showExpiredModal).toBe(false)
  })
})
