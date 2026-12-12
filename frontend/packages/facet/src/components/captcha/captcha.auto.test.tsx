import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import Captcha, { type CaptchaStatus } from './index'

// The proof-of-work runs in a worker. This one answers at once, or holds its answer until the test
// releases it, so a test can act in the middle of a solve.
let holdWorker = false
let heldAnswers: (() => void)[] = []
class FakeWorker {
  onmessage: ((e: MessageEvent) => void) | null = null
  onerror: (() => void) | null = null
  postMessage(_data: unknown) {
    const answer = () => this.onmessage?.({ data: { nonce: '42' } } as MessageEvent)
    if (holdWorker) heldAnswers.push(answer)
    else setTimeout(answer, 0)
  }
  terminate() {}
}
;(globalThis as unknown as Record<string, unknown>).Worker = FakeWorker

if (!globalThis.URL.createObjectURL) {
  globalThis.URL.createObjectURL = () => 'blob:fake'
  globalThis.URL.revokeObjectURL = () => {}
}

// jsdom has no scrolling. The puzzle's draggable piece asks for it on mount, which jsdom answers
// with a "Not implemented" line on the console for every test that draws a puzzle.
window.scrollTo = () => {}

const POW = {
  type: 'pow',
  seed: 'testseed',
  difficulty: 1,
  timestamp: '2026-01-01T00:00:00Z',
  signature: 'sig',
}

const SVG = '<svg xmlns="http://www.w3.org/2000/svg" width="10" height="10"></svg>'
const PUZZLE = {
  type: 'puzzle',
  background_svg: SVG,
  piece_svg: SVG,
  timestamp: '2026-01-01T00:00:00Z',
  signature: 'sig',
}

// The widget's sentences (MSG in the component).
const STOPPED = 'The security check did not finish.'
const REFUSED = 'The security check did not pass. Try again.'
const NOT_LOADED = 'The security check did not load.'
const OFFLINE = 'The security check did not load. Check your connection.'
const RATE = 'This network has sent too many requests. Please wait a moment.'
const CUT_OFF = 'The security check did not finish. Check your connection.'

interface Answer {
  ok?: boolean
  status?: number
  body?: unknown
}

/**
 * The service, as two functions asked once per request. Anything that is neither `/challenge` nor
 * `/verify` rejects, so an unexpected request fails a test instead of being answered quietly.
 *
 * A route may hand back the very same object every time (`POW` above). That is on purpose: the
 * widget must tell two challenges apart even then, and a start keyed on the object would stall
 * after the first refusal.
 */
function service(routes: { challenge: () => Answer; verify?: () => Answer }) {
  const urls: string[] = []
  globalThis.fetch = vi.fn((url: RequestInfo | URL) => {
    const u = String(url)
    urls.push(u)
    const answer = u.includes('/challenge')
      ? routes.challenge()
      : u.includes('/verify') && routes.verify
      ? routes.verify()
      : null
    if (!answer) return Promise.reject(new Error(`unexpected request: ${u}`))
    return Promise.resolve({
      ok: answer.ok ?? true,
      status: answer.status ?? 200,
      json: () => Promise.resolve(answer.body),
    })
  }) as unknown as typeof fetch
  return {
    challenges: () => urls.filter((u) => u.includes('/challenge')).length,
    verifies: () => urls.filter((u) => u.includes('/verify')).length,
  }
}

/** Long enough for a start that should not happen to have happened. */
const settle = () => new Promise((r) => setTimeout(r, 150))

/** True once anything matching the selector has been in the container, at any moment. */
function everDrawn(container: HTMLElement, selector: string): () => boolean {
  let seen = container.querySelector(selector) !== null
  const observer = new MutationObserver(() => {
    if (container.querySelector(selector) !== null) seen = true
  })
  observer.observe(container, { childList: true, subtree: true, attributes: true })
  return () => {
    if (container.querySelector(selector) !== null) seen = true
    return seen
  }
}

beforeEach(() => {
  holdWorker = false
  heldAnswers = []
})

afterEach(() => {
  vi.restoreAllMocks()
})

describe('Captcha start="auto"', () => {
  it('reports the token without a click, and draws no tick and no widget on the way', async () => {
    const net = service({
      challenge: () => ({ body: POW }),
      verify: () => ({ body: { valid: true, token: 'tok_auto' } }),
    })
    const onVerify = vi.fn()
    const { container } = render(<Captcha start="auto" apiUrl="http://x/api" onVerify={onVerify} />)
    const drawn = everDrawn(container, 'input[type="checkbox"], [role="group"], button, img')

    // While it runs, a screen reader is told so and nothing is shown.
    expect(screen.getByTestId('captcha-auto-status')).toHaveTextContent('Security check running')
    expect(screen.getByTestId('captcha-auto-status').className).toMatch(/\bsr-only\b/)

    await waitFor(() => expect(onVerify).toHaveBeenCalledWith('', '', 'tok_auto'))
    await waitFor(() =>
      expect(screen.getByTestId('captcha-auto-status')).toHaveTextContent('Security check passed')
    )

    expect(drawn()).toBe(false)
    expect(screen.queryByText('I am human')).toBeNull()
    expect(screen.queryByText('Verified human')).toBeNull()
    expect(net.challenges()).toBe(1)
    expect(net.verifies()).toBe(1)
  })

  it('does not hold the token back for the 1.5 s a visible tick is paced with', async () => {
    service({
      challenge: () => ({ body: POW }),
      verify: () => ({ body: { valid: true, token: 'tok_fast' } }),
    })
    const onVerify = vi.fn()
    const startedAt = performance.now()
    render(<Captcha start="auto" onVerify={onVerify} />)
    await waitFor(() => expect(onVerify).toHaveBeenCalled())
    expect(performance.now() - startedAt).toBeLessThan(1000)
  })

  it('sends the action with the answer', async () => {
    const bodies: string[] = []
    globalThis.fetch = vi.fn((url: RequestInfo | URL, init?: RequestInit) => {
      const u = String(url)
      if (u.includes('/verify')) {
        bodies.push(String(init?.body))
        return Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve({ valid: true, token: 't' }) })
      }
      return Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve(POW) })
    }) as unknown as typeof fetch
    const onVerify = vi.fn()
    render(<Captcha start="auto" action="signup" onVerify={onVerify} />)
    await waitFor(() => expect(onVerify).toHaveBeenCalled())
    expect(JSON.parse(bodies[0] ?? '{}')).toMatchObject({ type: 'pow', nonce: '42', action: 'signup' })
  })

  it('tries twice when the service keeps refusing, then stops and offers Retry', async () => {
    let valid = false
    const net = service({
      challenge: () => ({ body: POW }),
      verify: () => ({ body: valid ? { valid: true, token: 'tok_retry' } : { valid: false } }),
    })
    const onVerify = vi.fn()
    const errors: string[] = []
    const user = userEvent.setup()
    render(<Captcha start="auto" onVerify={onVerify} onError={(e) => errors.push(e)} />)

    await waitFor(() => expect(screen.getByText(STOPPED)).toBeInTheDocument())
    expect(screen.getByText('Security check')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Retry' })).toBeInTheDocument()
    expect(screen.queryByRole('checkbox')).toBeNull()

    // Two answers sent, three challenges fetched (the first, and one after each refusal), and it
    // stays there: nothing is asked again while nobody is watching.
    await settle()
    expect(net.verifies()).toBe(2)
    expect(net.challenges()).toBe(3)
    expect(onVerify).not.toHaveBeenCalled()
    // Reported once, with the sentence the visitor sees. The two refusals before it were silent.
    expect(errors).toEqual([STOPPED])

    // Retry starts the count again.
    valid = true
    await user.click(screen.getByRole('button', { name: 'Retry' }))
    await waitFor(() => expect(onVerify).toHaveBeenCalledWith('', '', 'tok_retry'))
    await waitFor(() =>
      expect(screen.getByTestId('captcha-auto-status')).toHaveTextContent('Security check passed')
    )
    expect(net.verifies()).toBe(3)
    expect(screen.queryByText(STOPPED)).toBeNull()
  })

  it('shows a puzzle the service asks for, without a tick', async () => {
    const net = service({ challenge: () => ({ body: PUZZLE }) })
    const statuses: CaptchaStatus[] = []
    render(<Captcha start="auto" onVerify={vi.fn()} onStatusChange={(s) => statuses.push(s)} />)

    await waitFor(() => expect(screen.getByText('Complete the challenge')).toBeInTheDocument())
    expect(screen.getByText('Drag the piece to complete the puzzle')).toBeInTheDocument()
    expect(screen.getByRole('group', { name: 'Security verification' })).toBeInTheDocument()
    expect(screen.queryByRole('checkbox')).toBeNull()
    expect(net.verifies()).toBe(0)
    // The status is told from an effect, a moment after the widget is drawn.
    await waitFor(() => expect(statuses[statuses.length - 1]).toBe('waiting'))
  })

  it('shows no error for a refusal the visitor never saw, when a puzzle follows it', async () => {
    let asked = 0
    const net = service({
      challenge: () => ({ body: asked++ === 0 ? POW : PUZZLE }),
      verify: () => ({ body: { valid: false } }),
    })
    const errors: string[] = []
    render(<Captcha start="auto" onVerify={vi.fn()} onError={(e) => errors.push(e)} />)

    await waitFor(() => expect(screen.getByText('Complete the challenge')).toBeInTheDocument())
    await settle()
    expect(screen.queryByText(REFUSED)).toBeNull()
    expect(screen.queryByText(STOPPED)).toBeNull()
    expect(errors).toEqual([])
    expect(net.verifies()).toBe(1)
  })

  it('stops with Retry when the challenge after a refusal cannot be fetched, and never restarts the old one', async () => {
    let asked = 0
    const net = service({
      challenge: () => (asked++ === 0 ? { body: POW } : { ok: false, status: 500, body: {} }),
      verify: () => ({ body: { valid: false } }),
    })
    const statuses: CaptchaStatus[] = []
    const user = userEvent.setup()
    render(<Captcha start="auto" onVerify={vi.fn()} onStatusChange={(s) => statuses.push(s)} />)

    // Without the stop this is an invisible dead end: nothing drawn, and no token on its way.
    await waitFor(() => expect(screen.getByRole('button', { name: 'Retry' })).toBeInTheDocument())
    expect(screen.getByText(NOT_LOADED)).toBeInTheDocument()
    await waitFor(() => expect(statuses[statuses.length - 1]).toBe('waiting'))
    await settle()
    expect(net.verifies()).toBe(1)

    // Retry while the service is still down: stopped again, and the first challenge (still in
    // state, long spent) is not solved a second time.
    await user.click(screen.getByRole('button', { name: 'Retry' }))
    await waitFor(() => expect(net.challenges()).toBe(3))
    await settle()
    expect(net.verifies()).toBe(1)
    expect(screen.getByRole('button', { name: 'Retry' })).toBeInTheDocument()
  })

  it('offers Retry when the first challenge cannot be fetched, and Retry then passes', async () => {
    let up = false
    service({
      challenge: () => (up ? { body: POW } : { ok: false, status: 500, body: {} }),
      verify: () => ({ body: { valid: true, token: 'tok_after_retry' } }),
    })
    const onVerify = vi.fn()
    const errors: string[] = []
    const user = userEvent.setup()
    render(<Captcha start="auto" onVerify={onVerify} onError={(e) => errors.push(e)} />)

    await waitFor(() => expect(screen.getByRole('button', { name: 'Retry' })).toBeInTheDocument())
    expect(screen.getByText('Security check')).toBeInTheDocument()
    expect(errors).toEqual([NOT_LOADED])

    up = true
    await user.click(screen.getByRole('button', { name: 'Retry' }))
    await waitFor(() => expect(onVerify).toHaveBeenCalledWith('', '', 'tok_after_retry'))
  })

  it('waits while disabled and starts when enabled', async () => {
    const net = service({
      challenge: () => ({ body: POW }),
      verify: () => ({ body: { valid: true, token: 'tok_enabled' } }),
    })
    const onVerify = vi.fn()
    const statuses: CaptchaStatus[] = []
    const { rerender } = render(
      <Captcha start="auto" disabled onVerify={onVerify} onStatusChange={(s) => statuses.push(s)} />
    )
    await waitFor(() => expect(net.challenges()).toBe(1))
    await settle()
    expect(net.verifies()).toBe(0)
    // Nothing runs, so a screen reader is not told that something does.
    expect(screen.getByTestId('captcha-auto-status')).toBeEmptyDOMElement()
    expect(statuses).toEqual(['working'])

    rerender(<Captcha start="auto" onVerify={onVerify} onStatusChange={(s) => statuses.push(s)} />)
    await waitFor(() => expect(onVerify).toHaveBeenCalledWith('', '', 'tok_enabled'))
    expect(net.verifies()).toBe(1)
  })

  it('does not start a second check when the parent re-renders with new callbacks', async () => {
    const net = service({
      challenge: () => ({ body: POW }),
      verify: () => ({ body: { valid: true, token: 'tok' } }),
    })
    const { rerender } = render(<Captcha start="auto" onVerify={() => {}} onError={() => {}} />)
    for (let i = 0; i < 5; i++) {
      rerender(<Captcha start="auto" onVerify={() => {}} onError={() => {}} />)
    }
    await waitFor(() =>
      expect(screen.getByTestId('captcha-auto-status')).toHaveTextContent('Security check passed')
    )
    for (let i = 0; i < 5; i++) {
      rerender(<Captcha start="auto" onVerify={() => {}} onError={() => {}} />)
    }
    await settle()
    expect(net.challenges()).toBe(1)
    expect(net.verifies()).toBe(1)
  })

  it('sends nothing and reports nothing when it unmounts while the proof-of-work is solved', async () => {
    holdWorker = true
    const net = service({
      challenge: () => ({ body: POW }),
      verify: () => ({ body: { valid: true, token: 'tok_late' } }),
    })
    const onVerify = vi.fn()
    const { unmount } = render(<Captcha start="auto" onVerify={onVerify} />)
    await waitFor(() => expect(heldAnswers).toHaveLength(1))

    unmount()
    heldAnswers[0]?.()
    await settle()

    expect(net.verifies()).toBe(0)
    expect(onVerify).not.toHaveBeenCalled()
  })

  it('control: the same held answer, released while mounted, is sent and earns the token', async () => {
    holdWorker = true
    const net = service({
      challenge: () => ({ body: POW }),
      verify: () => ({ body: { valid: true, token: 'tok_held' } }),
    })
    const onVerify = vi.fn()
    render(<Captcha start="auto" onVerify={onVerify} />)
    await waitFor(() => expect(heldAnswers).toHaveLength(1))
    expect(net.verifies()).toBe(0)

    heldAnswers[0]?.()
    await waitFor(() => expect(onVerify).toHaveBeenCalledWith('', '', 'tok_held'))
    expect(net.verifies()).toBe(1)
  })
})

describe('Captcha status', () => {
  it('start="auto": working, then verified, and never waiting on the way', async () => {
    service({
      challenge: () => ({ body: POW }),
      verify: () => ({ body: { valid: true, token: 'tok' } }),
    })
    const statuses: CaptchaStatus[] = []
    render(<Captcha start="auto" onVerify={vi.fn()} onStatusChange={(s) => statuses.push(s)} />)
    await waitFor(() => expect(statuses[statuses.length - 1]).toBe('verified'))
    expect(statuses).toEqual(['working', 'verified'])
  })

  it('the default start: working while it loads, waiting for the tick, working, verified', async () => {
    service({
      challenge: () => ({ body: POW }),
      verify: () => ({ body: { valid: true, token: 'tok' } }),
    })
    const statuses: CaptchaStatus[] = []
    const user = userEvent.setup()
    render(<Captcha onVerify={vi.fn()} onStatusChange={(s) => statuses.push(s)} />)
    await waitFor(() => expect(screen.getByText('I am human')).toBeInTheDocument())
    // The status is told from an effect, a moment after the label is drawn.
    await waitFor(() => expect(statuses).toEqual(['working', 'waiting']))

    await user.click(screen.getByLabelText('Verify you are human'))
    await waitFor(() => expect(statuses[statuses.length - 1]).toBe('verified'), { timeout: 4000 })
    expect(statuses).toEqual(['working', 'waiting', 'working', 'verified'])
  })

  it('reaches the latest callback when the parent passes a new one on every render', async () => {
    service({
      challenge: () => ({ body: POW }),
      verify: () => ({ body: { valid: true, token: 'tok' } }),
    })
    const first: CaptchaStatus[] = []
    const second: CaptchaStatus[] = []
    const { rerender } = render(<Captcha start="auto" disabled onVerify={vi.fn()} onStatusChange={(s) => first.push(s)} />)
    await waitFor(() => expect(first).toEqual(['working']))
    rerender(<Captcha start="auto" onVerify={vi.fn()} onStatusChange={(s) => second.push(s)} />)
    await waitFor(() => expect(second).toEqual(['verified']))
    // A new callback alone is no change of status: the first one was not called again.
    expect(first).toEqual(['working'])
  })
})

describe('Captcha default start, next to start="auto"', () => {
  it('still waits for the click: no answer is sent by itself', async () => {
    const net = service({
      challenge: () => ({ body: POW }),
      verify: () => ({ body: { valid: true, token: 'tok' } }),
    })
    const onVerify = vi.fn()
    render(<Captcha onVerify={onVerify} />)
    await waitFor(() => expect(screen.getByText('I am human')).toBeInTheDocument())
    await settle()
    expect(screen.getByRole('checkbox', { name: /verify you are human/i })).toBeInTheDocument()
    expect(net.verifies()).toBe(0)
    expect(onVerify).not.toHaveBeenCalled()
  })

  it('shows and reports a refused answer, where start="auto" stays silent', async () => {
    service({
      challenge: () => ({ body: POW }),
      verify: () => ({ body: { valid: false } }),
    })
    const errors: string[] = []
    const user = userEvent.setup()
    render(<Captcha onVerify={vi.fn()} onError={(e) => errors.push(e)} />)
    await waitFor(() => expect(screen.getByText('I am human')).toBeInTheDocument())
    await user.click(screen.getByLabelText('Verify you are human'))
    await waitFor(() => expect(screen.getByText(REFUSED)).toBeInTheDocument(), { timeout: 4000 })
    expect(errors).toEqual([REFUSED])
  })

  it('sends nothing when it unmounts while the proof-of-work is solved', async () => {
    holdWorker = true
    const net = service({
      challenge: () => ({ body: POW }),
      verify: () => ({ body: { valid: true, token: 'tok_late' } }),
    })
    const onVerify = vi.fn()
    const user = userEvent.setup()
    const { unmount } = render(<Captcha onVerify={onVerify} />)
    await waitFor(() => expect(screen.getByText('I am human')).toBeInTheDocument())
    await user.click(screen.getByLabelText('Verify you are human'))
    await waitFor(() => expect(heldAnswers).toHaveLength(1))

    unmount()
    heldAnswers[0]?.()
    await settle()

    expect(net.verifies()).toBe(0)
    expect(onVerify).not.toHaveBeenCalled()
  })
})

// Every sentence names the check, and the connection is named only when the request got no answer
// at all. A rejected fetch carries the browser's own wording ("Failed to fetch", "Load failed"),
// which must never reach the page.
describe('Captcha, what it says when something goes wrong', () => {
  it('a challenge request the service answers with an error: the check did not load', async () => {
    service({ challenge: () => ({ ok: false, status: 500, body: {} }) })
    const errors: string[] = []
    render(<Captcha onVerify={vi.fn()} onError={(e) => errors.push(e)} />)
    await waitFor(() => expect(screen.getByText(NOT_LOADED)).toBeInTheDocument())
    expect(errors).toEqual([NOT_LOADED])
    expect(screen.getByRole('button', { name: 'Retry' })).toBeInTheDocument()
  })

  it('a challenge request that gets no answer: the connection is named', async () => {
    globalThis.fetch = vi.fn(() => Promise.reject(new TypeError('Failed to fetch'))) as unknown as typeof fetch
    const errors: string[] = []
    render(<Captcha onVerify={vi.fn()} onError={(e) => errors.push(e)} />)
    await waitFor(() => expect(screen.getByText(OFFLINE)).toBeInTheDocument())
    expect(errors).toEqual([OFFLINE])
    expect(screen.queryByText(/failed to fetch/i)).toBeNull()
  })

  it('a challenge request the service limits: the visitor is asked to wait', async () => {
    service({ challenge: () => ({ ok: false, status: 429, body: { error: 'rate limit exceeded' } }) })
    render(<Captcha onVerify={vi.fn()} />)
    await waitFor(() => expect(screen.getByText(RATE)).toBeInTheDocument())
  })

  it('an answer that cannot be sent: the connection is named, never the browser\'s wording', async () => {
    globalThis.fetch = vi.fn((url: RequestInfo | URL) =>
      String(url).includes('/verify')
        ? Promise.reject(new TypeError('Load failed'))
        : Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve(POW) })
    ) as unknown as typeof fetch
    const errors: string[] = []
    const user = userEvent.setup()
    render(<Captcha onVerify={vi.fn()} onError={(e) => errors.push(e)} />)
    await waitFor(() => expect(screen.getByText('I am human')).toBeInTheDocument())
    await user.click(screen.getByLabelText('Verify you are human'))
    await waitFor(() => expect(screen.getByText(CUT_OFF)).toBeInTheDocument(), { timeout: 4000 })
    expect(errors).toEqual([CUT_OFF])
    expect(screen.queryByText(/load failed/i)).toBeNull()
  })

  it('an answer the service replies to with something that is no JSON: the check did not finish', async () => {
    globalThis.fetch = vi.fn((url: RequestInfo | URL) =>
      String(url).includes('/verify')
        ? Promise.resolve({ ok: false, status: 502, json: () => Promise.reject(new SyntaxError('Unexpected token <')) })
        : Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve(POW) })
    ) as unknown as typeof fetch
    const user = userEvent.setup()
    render(<Captcha onVerify={vi.fn()} />)
    await waitFor(() => expect(screen.getByText('I am human')).toBeInTheDocument())
    await user.click(screen.getByLabelText('Verify you are human'))
    await waitFor(() => expect(screen.getByText(STOPPED)).toBeInTheDocument(), { timeout: 4000 })
    expect(screen.queryByText(/unexpected token/i)).toBeNull()
  })
})
