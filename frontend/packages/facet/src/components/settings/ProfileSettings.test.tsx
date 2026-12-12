import { describe, it, expect, vi } from 'vitest'
import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import ProfileSettings from './ProfileSettings'

const mockUser = {
  email: 'test@ciphera.net',
  display_name: 'Test User',
  totp_enabled: false,
  preferences: {
    email_notifications: {
      new_file_received: true,
      file_downloaded: false,
      login_alerts: true,
      password_alerts: true,
      two_factor_alerts: true,
    },
  },
}

const baseProps = {
  user: mockUser,
  onUpdateProfile: vi.fn(() => Promise.resolve()),
  onUpdateDisplayName: vi.fn(() => Promise.resolve()),
  onUpdatePassword: vi.fn(() => Promise.resolve()),
  onDeleteAccount: vi.fn(() => Promise.resolve()),
  onDeleteAllFiles: vi.fn(() => Promise.resolve()),
  onSetup2FA: vi.fn(() => Promise.resolve({ secret: 'TESTSECRET', qr_code: 'data:image/png;base64,abc' })),
  onVerify2FA: vi.fn(() => Promise.resolve({ recovery_codes: ['aaaa-1111', 'bbbb-2222'] })),
  onDisable2FA: vi.fn(() => Promise.resolve()),
  onRegenerateRecoveryCodes: vi.fn(() => Promise.resolve({ recovery_codes: ['cccc-3333', 'dddd-4444'] })),
  onGetSessions: vi.fn(() => Promise.resolve({ sessions: [] })),
  onRevokeSession: vi.fn(() => Promise.resolve()),
  onUpdatePreferences: vi.fn(() => Promise.resolve()),
  deriveAuthKey: vi.fn((_password: string, _email: string) => Promise.resolve('derived-key-stub')),
  refreshUser: vi.fn(() => Promise.resolve()),
  logout: vi.fn(),
}

describe('ProfileSettings', () => {
  it('renders the Profile tab heading and email field', () => {
    const { container } = render(<ProfileSettings {...baseProps} activeTab="profile" hideNav />)
    expect(screen.getByDisplayValue('test@ciphera.net')).toBeInTheDocument()
    expect(screen.getByText('Profile Information')).toBeInTheDocument()
    const html = container.innerHTML
    expect(html).not.toMatch(/\brounded-xl\b/)
    expect(html).not.toMatch(/\brounded-2xl\b/)
    expect(html).not.toMatch(/\bbackdrop-blur\b/)
  })

  it('switches to the security tab when the Security nav button is clicked', async () => {
    const user = userEvent.setup()
    render(<ProfileSettings {...baseProps} />)
    const securityBtn = screen.getByRole('button', { name: /security/i })
    await user.click(securityBtn)
    // Sentence case, per the Facet design rule — chrome is not title-cased.
    expect(screen.getByText('Two-factor authentication')).toBeInTheDocument()
  })
})

describe('ProfileSettings passkey rename', () => {
  // A name is the ONLY thing that distinguishes one passkey row from another —
  // the id is a base64url credential handle and the date is just a date — so a
  // user with two devices otherwise has two identical rows and no safe way to
  // pick which one to remove.
  const passkeyProps = (overrides: Record<string, unknown> = {}) => ({
    ...baseProps,
    activeTab: 'security' as const,
    hideNav: true,
    onRegisterPasskey: vi.fn(() => Promise.resolve()),
    onListPasskeys: vi.fn(() =>
      Promise.resolve({
        credentials: [
          { id: 'cred-1', createdAt: '2026-09-01T10:00:00Z', display_name: 'MacBook', prf_enabled: true },
        ],
      })
    ),
    onDeletePasskey: vi.fn(() => Promise.resolve()),
    ...overrides,
  })

  it('renames a passkey and updates the row without a refetch', async () => {
    const user = userEvent.setup()
    const onRenamePasskey = vi.fn(() => Promise.resolve())
    const props = passkeyProps({ onRenamePasskey })
    render(<ProfileSettings {...props} />)

    expect(await screen.findByText('MacBook')).toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: 'Rename' }))

    const input = screen.getByLabelText('Passkey name')
    // The draft is SEEDED with the current name — a rename is usually an edit,
    // and an empty box would make the user retype what is already there.
    expect(input).toHaveValue('MacBook')

    await user.clear(input)
    await user.type(input, 'Work laptop')
    await user.click(screen.getByRole('button', { name: 'Save' }))

    expect(onRenamePasskey).toHaveBeenCalledWith('cred-1', 'Work laptop')
    // Optimistic local update: onListPasskeys must NOT be called a second time.
    expect(await screen.findByText('Work laptop')).toBeInTheDocument()
    expect(props.onListPasskeys).toHaveBeenCalledTimes(1)
  })

  it('trims the typed name and refuses to submit a blank one', async () => {
    const user = userEvent.setup()
    const onRenamePasskey = vi.fn(() => Promise.resolve())
    render(<ProfileSettings {...passkeyProps({ onRenamePasskey })} />)

    expect(await screen.findByText('MacBook')).toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: 'Rename' }))
    const input = screen.getByLabelText('Passkey name')

    await user.clear(input)
    await user.type(input, '   ')
    // Whitespace is not a name: the server requires display_name, and a blank
    // one would put the row back to the generic label the user is escaping.
    expect(screen.getByRole('button', { name: 'Save' })).toBeDisabled()
    expect(onRenamePasskey).not.toHaveBeenCalled()

    // Enter must not sneak past it either. This pins the HTML rule the
    // disabled button relies on: implicit submission does nothing when the
    // default button is disabled. Measured in jsdom — with the button ENABLED
    // the same keystroke does fire submit — so this assertion is about the
    // gate, not a no-op.
    await user.type(input, '{Enter}')
    expect(onRenamePasskey).not.toHaveBeenCalled()
    expect(screen.getByLabelText('Passkey name')).toBeInTheDocument()

    await user.clear(input)
    await user.type(input, '  Phone  ')
    await user.click(screen.getByRole('button', { name: 'Save' }))
    expect(onRenamePasskey).toHaveBeenCalledWith('cred-1', 'Phone')
  })

  it('keeps the editor open with the typed name when the rename fails', async () => {
    const user = userEvent.setup()
    const onRenamePasskey = vi.fn(() => Promise.reject(new Error('nope')))
    render(<ProfileSettings {...passkeyProps({ onRenamePasskey })} />)

    expect(await screen.findByText('MacBook')).toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: 'Rename' }))
    await user.clear(screen.getByLabelText('Passkey name'))
    await user.type(screen.getByLabelText('Passkey name'), 'Phone')
    await user.click(screen.getByRole('button', { name: 'Save' }))

    // No silent close and no lost draft — the user retries from where they were.
    expect(await screen.findByLabelText('Passkey name')).toHaveValue('Phone')
    expect(screen.queryByText('Phone', { selector: 'span' })).not.toBeInTheDocument()
  })

  it('renders no Rename affordance when the host does not supply the handler', async () => {
    // Independently gated: a host on a backend without PATCH
    // /webauthn/credentials/:id renders exactly the previous row.
    render(<ProfileSettings {...passkeyProps()} />)
    expect(await screen.findByText('MacBook')).toBeInTheDocument()
    expect(screen.getByRole('button', { name: 'Remove' })).toBeInTheDocument()
    expect(screen.queryByRole('button', { name: 'Rename' })).not.toBeInTheDocument()
  })
})

// 🔑 The sign-out is part of the action, not an aftermath. Changing a password
// revokes every session server-side, including the one reading the form, so
// somebody deciding whether to start is entitled to know before they type.
// Approved 09-09-2026 in the settings-ceremonies round; both surviving mocks
// carried it. A toast afterwards is not the same promise.
describe('ProfileSettings — the password section says what it costs', () => {
  it('warns that changing the password signs every device out, in the section description', () => {
    render(<ProfileSettings {...baseProps} activeTab="security" />)
    const warned = screen
      .getAllByText(/signs you out of every device, including this one/i)
      .filter((el) => el.tagName === 'P')
    expect(warned.length).toBeGreaterThan(0)
    // It sits with the section's OWN description, not in a banner bolted beside
    // it — that placement is what the round approved.
    expect(warned[0]?.textContent).toMatch(/Update your password to keep your account secure\./)
  })
})
