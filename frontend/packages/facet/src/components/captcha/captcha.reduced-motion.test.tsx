import { describe, it, expect, vi } from 'vitest'
import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'

vi.mock('framer-motion', async (importOriginal) => {
  const actual = await importOriginal<typeof import('framer-motion')>()
  return { ...actual, useReducedMotion: () => true }
})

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

describe('verifying ring under prefers-reduced-motion', () => {
  it('renders a static dashed ring instead of the draw animation', async () => {
    globalThis.fetch = vi.fn((url: RequestInfo | URL) => {
      const u = String(url)
      if (u.includes('/challenge')) {
        return Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve(POW_CHALLENGE) })
      }
      return Promise.resolve({ ok: true, status: 200, json: () => Promise.resolve({ valid: true, token: 'tok' }) })
    }) as unknown as typeof fetch
    const user = userEvent.setup()
    render(<Captcha onVerify={vi.fn()} />)

    await waitFor(() => expect(screen.getByText('I am human')).toBeInTheDocument())
    await user.click(screen.getByLabelText('Verify you are human'))

    await waitFor(() => expect(screen.getByTestId('captcha-verify-ring')).toBeInTheDocument())
    const rect = screen.getByTestId('captcha-verify-ring').querySelector('rect')
    expect(rect).not.toBeNull()
    expect(rect!.getAttribute('stroke-dasharray')).toBe('3 3')
  })
})
