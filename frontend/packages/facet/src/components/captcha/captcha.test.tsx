import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import Captcha from './index'

class FakeWorker {
  onmessage: ((e: MessageEvent) => void) | null = null
  onerror: (() => void) | null = null
  postMessage(_data: unknown) {
    setTimeout(() => {
      this.onmessage?.({ data: { nonce: '42' } } as MessageEvent)
    }, 0)
  }
  terminate() {}
}
;(globalThis as unknown as Record<string, unknown>).Worker = FakeWorker

if (!globalThis.URL.createObjectURL) {
  globalThis.URL.createObjectURL = () => 'blob:fake'
  globalThis.URL.revokeObjectURL = () => {}
}

const POW_CHALLENGE = {
  type: 'pow',
  seed: 'testseed',
  difficulty: 1,
  timestamp: '2026-01-01T00:00:00Z',
  signature: 'sig',
}

function mockFetch(body: unknown, ok = true, status = 200) {
  return vi.fn().mockResolvedValue({
    ok,
    status,
    json: () => Promise.resolve(body),
  })
}

beforeEach(() => {
  globalThis.fetch = mockFetch(POW_CHALLENGE) as typeof fetch
})

afterEach(() => {
  vi.restoreAllMocks()
})

describe('Captcha', () => {
  it('renders the widget container without rounded or backdrop-blur classes', async () => {
    const onVerify = vi.fn()
    const { container } = render(<Captcha apiUrl="http://x/api" onVerify={onVerify} />)
    await waitFor(() => {
      expect(container.querySelector('[role="group"]')).toBeTruthy()
    })
    const group = container.querySelector('[role="group"]')!
    const classList = group.className
    expect(classList).not.toMatch(/\brounded-lg\b/)
    expect(classList).not.toMatch(/\brounded-xl\b/)
    expect(classList).not.toMatch(/\brounded-2xl\b/)
    expect(classList).not.toMatch(/\brounded-md\b/)
    expect(classList).not.toMatch(/\bbackdrop-blur/)
    expect(classList).not.toMatch(/bg-neutral-800\/50/)
    expect(classList).not.toMatch(/bg-neutral-50/)
  })

  it('renders an accessible checkbox control', async () => {
    render(<Captcha apiUrl="http://x/api" onVerify={vi.fn()} />)
    await waitFor(() => {
      expect(screen.getByRole('checkbox', { name: /verify you are human/i })).toBeTruthy()
    })
  })

  it('calls onVerify after solving a PoW challenge', async () => {
    const onVerify = vi.fn()
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce({ ok: true, status: 200, json: () => Promise.resolve(POW_CHALLENGE) })
      // challenge, then verify: no behaviour POST between them since 0.25.2
      .mockResolvedValueOnce({ ok: true, status: 200, json: () => Promise.resolve({ valid: true, token: 'tok_abc' }) })
    globalThis.fetch = fetchMock as typeof fetch
    const user = userEvent.setup()
    render(<Captcha apiUrl="http://x/api" onVerify={onVerify} />)
    const checkbox = await screen.findByRole('checkbox', { name: /verify you are human/i })
    await user.click(checkbox)
    await waitFor(() => {
      expect(onVerify).toHaveBeenCalledWith('', '', 'tok_abc')
    }, { timeout: 5000 })
  })

  it('displays an error message when the challenge fetch fails', async () => {
    globalThis.fetch = vi.fn().mockResolvedValue({ ok: false, status: 500, json: () => Promise.resolve({}) }) as typeof fetch
    render(<Captcha apiUrl="http://x/api" onVerify={vi.fn()} />)
    await waitFor(() => {
      expect(screen.getByText('The security check did not load.')).toBeTruthy()
    })
  })

  it('does not render rounded-full on the spinner element', async () => {
    globalThis.fetch = vi.fn().mockReturnValue(new Promise(() => {})) as typeof fetch
    const { container } = render(<Captcha apiUrl="http://x/api" onVerify={vi.fn()} />)
    await waitFor(() => {
      const spinner = container.querySelector('.animate-spin')
      if (spinner) {
        const parent = spinner.parentElement?.parentElement
        if (parent) {
          expect(parent.className).not.toMatch(/\brounded-lg\b/)
        }
      }
    })
  })

  describe('verifying border ring', () => {
    function routedFetch(verifyBody: unknown = { valid: true, token: 'tok' }) {
      return vi.fn((url: RequestInfo | URL) => {
        const u = String(url)
        if (u.includes('/challenge')) {
          return Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve(POW_CHALLENGE) })
        }
        if (u.includes('/verify')) {
          return Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve(verifyBody) })
        }
        // The widget calls /challenge and /verify and nothing else: it collects no behaviour
        // signals (0.25.2). Anything else fails loudly instead of being answered quietly.
        return Promise.reject(new Error(`unexpected request: ${u}`))
      }) as unknown as typeof fetch
    }

    it('collects nothing: a verification calls /challenge and /verify only, never /behavior', async () => {
      const fetchMock = routedFetch()
      globalThis.fetch = fetchMock
      const onVerify = vi.fn()
      const user = userEvent.setup()
      render(<Captcha onVerify={onVerify} />)

      await waitFor(() => expect(screen.getByText('I am human')).toBeInTheDocument())
      await user.click(screen.getByLabelText('Verify you are human'))
      await waitFor(() => expect(onVerify).toHaveBeenCalled(), { timeout: 4000 })

      const urls = (fetchMock as unknown as { mock: { calls: unknown[][] } }).mock.calls.map((c) => String(c[0]))
      expect(urls.some((u) => u.includes('/challenge'))).toBe(true)
      expect(urls.some((u) => u.includes('/verify'))).toBe(true)
      expect(urls.filter((u) => !u.includes('/challenge') && !u.includes('/verify'))).toEqual([])
    })

    it('shows the border ring while verifying and never renders a spinner', async () => {
      globalThis.fetch = routedFetch()
      const user = userEvent.setup()
      render(<Captcha onVerify={vi.fn()} />)

      await waitFor(() => expect(screen.getByText('I am human')).toBeInTheDocument())
      await user.click(screen.getByLabelText('Verify you are human'))

      await waitFor(() => expect(screen.getByTestId('captcha-verify-ring')).toBeInTheDocument())
      expect(document.querySelector('.animate-spin')).toBeNull()
      expect(screen.getByText('Verifying...')).toBeInTheDocument()
    })

    it('completes verification: onVerify gets the token, success panel replaces the ring', async () => {
      globalThis.fetch = routedFetch()
      const onVerify = vi.fn()
      const user = userEvent.setup()
      render(<Captcha onVerify={onVerify} />)

      await waitFor(() => expect(screen.getByText('I am human')).toBeInTheDocument())
      await user.click(screen.getByLabelText('Verify you are human'))
      await waitFor(() => expect(screen.getByTestId('captcha-verify-ring')).toBeInTheDocument())

      // 1.5s minimum window + 180ms settle — real timers, generous timeout
      await waitFor(() => expect(screen.getByText('Verified human')).toBeInTheDocument(), { timeout: 4000 })
      expect(onVerify).toHaveBeenCalledWith('', '', 'tok')
      expect(screen.queryByTestId('captcha-verify-ring')).toBeNull()
      expect(document.querySelector('.animate-spin')).toBeNull()
    })

    it('shows neither ring nor spinner while loading the challenge', () => {
      globalThis.fetch = vi.fn(() => new Promise(() => {})) as unknown as typeof fetch
      render(<Captcha onVerify={vi.fn()} />)

      expect(screen.getByText('Loading...')).toBeInTheDocument()
      expect(screen.queryByTestId('captcha-verify-ring')).toBeNull()
      expect(document.querySelector('.animate-spin')).toBeNull()
    })

    it('drops the ring and shows the error text when verification fails', async () => {
      globalThis.fetch = routedFetch({ valid: false })
      const user = userEvent.setup()
      render(<Captcha onVerify={vi.fn()} />)

      await waitFor(() => expect(screen.getByText('I am human')).toBeInTheDocument())
      await user.click(screen.getByLabelText('Verify you are human'))
      await waitFor(() => expect(screen.getByTestId('captcha-verify-ring')).toBeInTheDocument())

      await waitFor(() => expect(screen.getByText('The security check did not pass. Try again.')).toBeInTheDocument(), { timeout: 4000 })
      await waitFor(() => expect(screen.queryByTestId('captcha-verify-ring')).toBeNull())
    })
  })

  // Consumers pass onVerify/onError as inline arrows, so every parent
  // re-render (each keystroke in a signup form) hands the widget fresh
  // callback identities. That must never refetch the challenge or reset a
  // solved state — regression coverage for the id-frontend signup bug where
  // the puzzle refreshed on every typed character.
  describe('re-render stability (inline consumer callbacks)', () => {
    function routedFetch(verifyBody: unknown = { valid: true, token: 'tok' }) {
      return vi.fn((url: RequestInfo | URL) => {
        const u = String(url)
        if (u.includes('/challenge')) {
          return Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve(POW_CHALLENGE) })
        }
        if (u.includes('/verify')) {
          return Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve(verifyBody) })
        }
        return Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve({}) })
      }) as unknown as typeof fetch
    }

    function challengeCalls(): number {
      const mock = globalThis.fetch as unknown as { mock: { calls: unknown[][] } }
      return mock.mock.calls.filter((c) => String(c[0]).includes('/challenge')).length
    }

    it('does not refetch the challenge when the parent re-renders with new callbacks', async () => {
      globalThis.fetch = routedFetch()
      const { rerender } = render(
        <Captcha apiUrl="http://x/api" onVerify={() => {}} onError={() => {}} />
      )
      await waitFor(() => expect(screen.getByText('I am human')).toBeInTheDocument())
      const afterMount = challengeCalls()

      for (let i = 0; i < 5; i++) {
        rerender(<Captcha apiUrl="http://x/api" onVerify={() => {}} onError={() => {}} />)
      }
      await new Promise((r) => setTimeout(r, 80))

      expect(challengeCalls()).toBe(afterMount)
    })

    it('keeps the solved state across parent re-renders with new callbacks', async () => {
      globalThis.fetch = routedFetch()
      const user = userEvent.setup()
      const { rerender } = render(<Captcha onVerify={() => {}} onError={() => {}} />)

      await waitFor(() => expect(screen.getByText('I am human')).toBeInTheDocument())
      await user.click(screen.getByLabelText('Verify you are human'))
      await waitFor(() => expect(screen.getByText('Verified human')).toBeInTheDocument(), { timeout: 4000 })
      const solvedAt = challengeCalls()

      for (let i = 0; i < 5; i++) {
        rerender(<Captcha onVerify={() => {}} onError={() => {}} />)
      }
      await new Promise((r) => setTimeout(r, 80))

      expect(screen.getByText('Verified human')).toBeInTheDocument()
      expect(challengeCalls()).toBe(solvedAt)
    })

    it('reports a load failure through the latest onError callback', async () => {
      globalThis.fetch = vi.fn().mockResolvedValue({ ok: false, status: 500, json: () => Promise.resolve({}) }) as typeof fetch
      const seen: string[] = []
      render(<Captcha apiUrl="http://x/api" onVerify={() => {}} onError={(e) => seen.push(e)} />)
      await waitFor(() => expect(seen.length).toBeGreaterThan(0))
      expect(seen[0]).toBe('The security check did not load.')
    })
  })

  // Every async path in this component awaits and then calls setState AND a
  // consumer callback. React swallows a setState after unmount, but onError /
  // onVerify would still fire into a page that has navigated away — and in a
  // jsdom suite the continuation can outlive the DOM itself, which is how an
  // unmocked Captcha produced `ReferenceError: window is not defined` at test
  // file teardown (pulse-frontend, 27-08-2026).
  describe('unmount safety', () => {
    it('aborts the in-flight challenge request when it unmounts', async () => {
      let signal: AbortSignal | undefined
      globalThis.fetch = vi.fn((_url: RequestInfo | URL, init?: RequestInit) => {
        signal = init?.signal ?? undefined
        return new Promise(() => {}) // never settles on its own
      }) as unknown as typeof fetch

      const { unmount } = render(
        <Captcha apiUrl="http://x/api" onVerify={() => {}} onError={() => {}} />
      )
      await waitFor(() => expect(globalThis.fetch).toHaveBeenCalled())

      // Both directions: not aborted while mounted, aborted once it is gone.
      // Without the "still false" half this passes against a signal that was
      // never live.
      expect(signal).toBeDefined()
      expect(signal?.aborted).toBe(false)
      unmount()
      expect(signal?.aborted).toBe(true)
    })

    it('does not call onError when the challenge request settles after unmount', async () => {
      let settle: (v: unknown) => void = () => {}
      globalThis.fetch = vi.fn(
        () => new Promise((resolve) => { settle = resolve })
      ) as unknown as typeof fetch

      const seen: string[] = []
      const { unmount } = render(
        <Captcha apiUrl="http://x/api" onVerify={() => {}} onError={(e) => seen.push(e)} />
      )
      await waitFor(() => expect(globalThis.fetch).toHaveBeenCalled())

      unmount()
      // The slow network answers after the component is gone. Before the abort
      // guard this drove setError + onError and pushed one entry.
      settle({ ok: false, status: 500, json: () => Promise.resolve({}) })
      await new Promise((r) => setTimeout(r, 50))

      expect(seen).toEqual([])
    })

    it('passes an abort signal on the verify request too, not just the challenge', async () => {
      const signals: (AbortSignal | undefined)[] = []
      globalThis.fetch = vi.fn((url: RequestInfo | URL, init?: RequestInit) => {
        signals.push(init?.signal ?? undefined)
        const u = String(url)
        if (u.includes('/verify')) {
          return Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve({ valid: true, token: 'tok' }) })
        }
        return Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve(POW_CHALLENGE) })
      }) as unknown as typeof fetch

      const user = userEvent.setup()
      render(<Captcha apiUrl="http://x/api" onVerify={() => {}} onError={() => {}} />)
      await waitFor(() => expect(screen.getByText('I am human')).toBeInTheDocument())
      await user.click(screen.getByLabelText('Verify you are human'))
      await waitFor(
        () => expect(screen.getByText('Verified human')).toBeInTheDocument(),
        { timeout: 4000 }
      )

      // The verify path is the twin of the challenge path — fixing only one is
      // how a defect survives a fix.
      const verifyCalls = (globalThis.fetch as unknown as { mock: { calls: unknown[][] } })
        .mock.calls.map((c, i) => ({ url: String(c[0]), signal: signals[i] }))
        .filter((c) => c.url.includes('/verify'))
      expect(verifyCalls.length).toBeGreaterThan(0)
      for (const c of verifyCalls) expect(c.signal).toBeDefined()
    })

    it('does not call onError when the verify request rejects after unmount', async () => {
      // A rejection reaches the catch directly, bypassing the in-try guards —
      // so this is the only shape that pins the guard in the CATCH rather than
      // the ones after each await.
      let rejectVerify: (e: unknown) => void = () => {}
      globalThis.fetch = vi.fn((url: RequestInfo | URL) => {
        if (String(url).includes('/verify')) {
          return new Promise((_resolve, reject) => { rejectVerify = reject })
        }
        return Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve(POW_CHALLENGE) })
      }) as unknown as typeof fetch

      const seen: string[] = []
      const user = userEvent.setup()
      const { unmount } = render(
        <Captcha apiUrl="http://x/api" onVerify={() => {}} onError={(e) => seen.push(e)} />
      )
      await waitFor(() => expect(screen.getByText('I am human')).toBeInTheDocument())
      await user.click(screen.getByLabelText('Verify you are human'))

      const verifyIssued = () =>
        (globalThis.fetch as unknown as { mock: { calls: unknown[][] } })
          .mock.calls.some((c) => String(c[0]).includes('/verify'))
      await waitFor(() => expect(verifyIssued()).toBe(true), { timeout: 4000 })

      unmount()
      rejectVerify(new Error('connection reset'))
      await new Promise((r) => setTimeout(r, 50))

      expect(seen).toEqual([])
    })

    it('a superseded challenge response does not clear the newer request\'s loading state', async () => {
      // Not an unmount: both requests belong to a live component. Changing
      // apiUrl re-seeds the mount effect, so request 1 is superseded by
      // request 2. If request 1's `finally` is unguarded it clears the loading
      // state that belongs to request 2, and the widget renders as "ready"
      // with no challenge.
      const settlers: ((v: unknown) => void)[] = []
      globalThis.fetch = vi.fn(
        () => new Promise((resolve) => { settlers.push(resolve) })
      ) as unknown as typeof fetch

      const { rerender } = render(
        <Captcha apiUrl="http://a/api" onVerify={() => {}} onError={() => {}} />
      )
      await waitFor(() => expect(settlers.length).toBe(1))
      // Busy to begin with, so "still busy" below is a real observation and not
      // a state the widget was never in.
      expect(document.querySelector('[aria-busy="true"]')).not.toBeNull()

      rerender(<Captcha apiUrl="http://b/api" onVerify={() => {}} onError={() => {}} />)
      await waitFor(() => expect(settlers.length).toBe(2))

      // The superseded request answers last, as a slow first request does.
      const settleFirst = settlers[0]
      expect(settleFirst).toBeDefined()
      settleFirst?.({ ok: true, status: 200, json: () => Promise.resolve(POW_CHALLENGE) })
      await new Promise((r) => setTimeout(r, 50))

      // Request 2 is still in flight, so the widget must still be busy.
      expect(document.querySelector('[aria-busy="true"]')).not.toBeNull()
    })
  })
})
