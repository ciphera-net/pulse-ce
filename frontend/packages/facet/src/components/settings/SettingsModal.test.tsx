import React from 'react'
import { describe, it, expect, vi } from 'vitest'
import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { SettingsModal } from './SettingsModal'
import type { SettingsSection } from './SettingsModal'

const sections: SettingsSection[] = [
  {
    id: 'account',
    label: 'Account',
    defaultExpanded: true,
    items: [
      { id: 'profile', label: 'Profile', content: <div>Profile content</div> },
      { id: 'security', label: 'Security', content: <div>Security content</div> },
    ],
  },
  {
    id: 'app',
    label: 'Application',
    items: [
      { id: 'appearance', label: 'Appearance', content: <div>Appearance content</div> },
      { id: 'docs-link', label: 'Documentation', href: 'https://example.com', external: true },
    ],
  },
]

describe('SettingsModal', () => {
  it('renders section labels when open', () => {
    render(<SettingsModal open sections={sections} onClose={vi.fn()} />)
    expect(screen.getByText('Account')).toBeInTheDocument()
    expect(screen.getByText('Application')).toBeInTheDocument()
  })

  it('shows active item content in the content pane', () => {
    render(<SettingsModal open sections={sections} onClose={vi.fn()} defaultItem="profile" />)
    expect(screen.getByText('Profile content')).toBeInTheDocument()
  })

  it('calls onClose when the close button is clicked', async () => {
    const user = userEvent.setup()
    const onClose = vi.fn()
    render(<SettingsModal open sections={sections} onClose={onClose} />)
    const closeByClass = document.querySelector('button.p-1') as HTMLElement
    await user.click(closeByClass)
    expect(onClose).toHaveBeenCalledTimes(1)
  })

  it('switches active content when a sidebar item is clicked', async () => {
    const user = userEvent.setup()
    render(<SettingsModal open sections={sections} onClose={vi.fn()} defaultItem="profile" />)
    expect(screen.getByText('Profile content')).toBeInTheDocument()
    await user.click(screen.getByRole('button', { name: 'Security' }))
    expect(screen.getByText('Security content')).toBeInTheDocument()
  })

  it('does not render rounded-2xl or backdrop-blur classes in the DOM', () => {
    const { container } = render(<SettingsModal open sections={sections} onClose={vi.fn()} />)
    const html = container.innerHTML
    expect(html).not.toMatch(/rounded-2xl/)
    expect(html).not.toMatch(/rounded-xl/)
    expect(html).not.toMatch(/backdrop-blur/)
    expect(html).not.toMatch(/rounded-lg/)
  })

  it('does not render when closed', () => {
    render(<SettingsModal open={false} sections={sections} onClose={vi.fn()} />)
    expect(screen.queryByText('Account')).not.toBeInTheDocument()
  })
})
