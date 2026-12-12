import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { describe, it, expect, vi } from 'vitest'
import SessionExpiryWarning from './SessionExpiryWarning'

describe('SessionExpiryWarning', () => {
  it('renders nothing when show is false', () => {
    const { container } = render(<SessionExpiryWarning show={false} onSignIn={vi.fn()} />)
    expect(container.firstChild).toBeNull()
  })

  it('shows the warning dialog when show is true', () => {
    render(<SessionExpiryWarning show={true} onSignIn={vi.fn()} />)
    expect(screen.getByText('Session expired')).toBeInTheDocument()
    expect(screen.getByText(/your session has expired/i)).toBeInTheDocument()
    expect(screen.getByRole('button', { name: /sign in again/i })).toBeInTheDocument()
  })

  it('calls onSignIn when the button is clicked', async () => {
    const user = userEvent.setup()
    const onSignIn = vi.fn()
    render(<SessionExpiryWarning show={true} onSignIn={onSignIn} />)
    await user.click(screen.getByRole('button', { name: /sign in again/i }))
    expect(onSignIn).toHaveBeenCalledOnce()
  })

  it('falls back to onExpired when onSignIn is not provided', async () => {
    const user = userEvent.setup()
    const onExpired = vi.fn()
    render(<SessionExpiryWarning show={true} onExpired={onExpired} />)
    await user.click(screen.getByRole('button', { name: /sign in again/i }))
    expect(onExpired).toHaveBeenCalledOnce()
  })

  it('overlay has no rounded or backdrop-blur classes', () => {
    const { container } = render(<SessionExpiryWarning show={true} onSignIn={vi.fn()} />)
    const overlay = container.firstChild as HTMLElement
    expect(overlay.className).not.toMatch(/rounded-(?!none)/u)
    expect(overlay.className).not.toMatch(/backdrop-blur/)
  })

  it('dialog panel has rounded-none and no backdrop-blur', () => {
    render(<SessionExpiryWarning show={true} onSignIn={vi.fn()} />)
    const panel = screen.getByText('Session expired').closest('.w-full.max-w-sm') as HTMLElement
    expect(panel.className).toContain('rounded-none')
    expect(panel.className).not.toMatch(/rounded-(?:sm|md|lg|xl|2xl|3xl)/)
    expect(panel.className).not.toMatch(/backdrop-blur/)
  })
})
