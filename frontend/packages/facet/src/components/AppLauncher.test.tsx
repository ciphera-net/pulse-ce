import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import AppLauncher, { CipheraApp } from './AppLauncher'

const mockApps: CipheraApp[] = [
  { id: 'pulse', name: 'Pulse', description: 'Analytics dashboard', icon: '/pulse-icon.png', href: 'https://pulse.ciphera.net', isAvailable: true, isExternal: false },
  { id: 'auth', name: 'Auth', description: 'Identity service', icon: '/auth-icon.png', href: 'https://id.ciphera.net', isAvailable: true, isExternal: false },
]

const LinkComponent = (props: React.AnchorHTMLAttributes<HTMLAnchorElement>) => <a {...props} />

describe('AppLauncher', () => {
  it('renders the trigger button', () => {
    render(<AppLauncher apps={mockApps} currentAppId="pulse" LinkComponent={LinkComponent} />)
    expect(screen.getByRole('button', { name: /ciphera apps/i })).toBeInTheDocument()
  })

  it('opens the launcher and renders app entries on trigger click', async () => {
    const user = userEvent.setup()
    render(<AppLauncher apps={mockApps} currentAppId="pulse" LinkComponent={LinkComponent} />)
    await user.click(screen.getByRole('button', { name: /ciphera apps/i }))
    expect(screen.getByText('Pulse')).toBeInTheDocument()
    expect(screen.getByText('Auth')).toBeInTheDocument()
  })

  it('panel container has no backdrop-blur class', async () => {
    const user = userEvent.setup()
    render(<AppLauncher apps={mockApps} currentAppId="pulse" LinkComponent={LinkComponent} />)
    await user.click(screen.getByRole('button', { name: /ciphera apps/i }))
    const allHTML = document.body.innerHTML
    expect(allHTML).not.toMatch(/backdrop-blur/)
    expect(allHTML).not.toMatch(/backdrop-saturate/)
  })

  it('panel uses rounded-none (sharp corners)', async () => {
    const user = userEvent.setup()
    render(<AppLauncher apps={mockApps} currentAppId="pulse" LinkComponent={LinkComponent} />)
    await user.click(screen.getByRole('button', { name: /ciphera apps/i }))
    const panel = document.body.querySelector('[class*="rounded-none"]')
    expect(panel).not.toBeNull()
    expect(document.body.innerHTML).not.toMatch(/rounded-xl|rounded-lg|rounded-md|rounded-sm/)
  })

  it('calls onAppClick when a non-current app is clicked', async () => {
    const user = userEvent.setup()
    const onAppClick = vi.fn()
    render(<AppLauncher apps={mockApps} currentAppId="pulse" onAppClick={onAppClick} LinkComponent={LinkComponent} />)
    await user.click(screen.getByRole('button', { name: /ciphera apps/i }))
    await user.click(screen.getByText('Auth'))
    expect(onAppClick).toHaveBeenCalledWith(mockApps[1])
  })

  it('returns null when apps array is empty', () => {
    const { container } = render(<AppLauncher apps={[]} currentAppId="pulse" LinkComponent={LinkComponent} />)
    expect(container.firstChild).toBeNull()
  })
})
