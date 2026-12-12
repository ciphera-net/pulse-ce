import React from 'react'
import { describe, it, expect, vi, beforeEach } from 'vitest'
import { render, screen, waitFor } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import UserMenu from './UserMenu'
import type { AuthState, LinkComponentType } from '../types'

const LinkComponent: LinkComponentType = ({ href, children, ...rest }) => (
  <a href={href as string} {...rest}>{children}</a>
)

function makeAuth(overrides: Partial<AuthState> = {}): AuthState {
  return {
    user: {
      display_name: 'Ada Lovelace',
      email: 'ada@ciphera.net',
    },
    loading: false,
    logout: vi.fn(),
    ...overrides,
  } as unknown as AuthState
}

describe('UserMenu', () => {
  beforeEach(() => {})

  // The compact variant serves two placements and they need different metrics.
  // In a header cluster it sits beside the notification bell; when it kept the
  // sidebar ROW recipe there it rendered 48x44 against the bell's 36x36 — a
  // visibly taller, wider hover than its neighbours.
  describe('compact trigger metric', () => {
    it('is a fixed-size icon button when it has no label', () => {
      render(<UserMenu auth={makeAuth()} LinkComponent={LinkComponent} compact />)
      const trigger = screen.getByRole('button')
      // Same box as the other ghost icons in a header cluster.
      expect(trigger.className).toContain('w-11')
      expect(trigger.className).toContain('md:w-auto')
      expect(trigger.className).toContain('p-2')
      // The row recipe must NOT leak in — w-full is what stretched the target.
      expect(trigger.className).not.toContain('w-full')
      expect(trigger.className).not.toContain('px-2.5')
    })

    it('keeps the full-width row recipe when it has a label', () => {
      render(
        <UserMenu auth={makeAuth()} LinkComponent={LinkComponent} compact>
          <span>Profile</span>
        </UserMenu>,
      )
      const trigger = screen.getByRole('button')
      expect(trigger.className).toContain('w-full')
      expect(trigger.className).toContain('px-2.5')
      expect(screen.getByText('Profile')).toBeTruthy()
    })

    it('hovers with the same translucent overlay in both placements', () => {
      const { unmount } = render(<UserMenu auth={makeAuth()} LinkComponent={LinkComponent} compact />)
      expect(screen.getByRole('button').className).toContain('hover:bg-white/[0.06]')
      unmount()
      render(
        <UserMenu auth={makeAuth()} LinkComponent={LinkComponent} compact>
          <span>Profile</span>
        </UserMenu>,
      )
      expect(screen.getByRole('button').className).toContain('hover:bg-white/[0.06]')
    })
  })

  it('renders the trigger with the user display name', () => {
    render(<UserMenu auth={makeAuth()} LinkComponent={LinkComponent} />)
    expect(screen.getByText('Ada Lovelace')).toBeTruthy()
  })

  it('opens the dropdown on click and shows a Sign Out item', async () => {
    const user = userEvent.setup()
    render(<UserMenu auth={makeAuth()} LinkComponent={LinkComponent} />)
    await user.click(screen.getByRole('button'))
    expect(screen.getByText('Sign Out')).toBeTruthy()
  })

  it('calls logout when Sign Out is clicked', async () => {
    const logout = vi.fn()
    const user = userEvent.setup()
    render(<UserMenu auth={makeAuth({ logout })} LinkComponent={LinkComponent} />)
    await user.click(screen.getByRole('button'))
    await user.click(screen.getByText('Sign Out'))
    expect(logout).toHaveBeenCalledOnce()
  })

  /**
   * ── The identity slot ──────────────────────────────────────────────────────
   *
   * 🔴 SHIPPED WRONG, AND FOUND BY THE OWNER. `user.email` was printed
   * unguarded while `display_name` beside it was guarded, so a zero-knowledge
   * session that could not be named drew "Signed in as" over two empty rows.
   * Under zero-knowledge identity that is not an edge case: the address lives
   * in a client-side vault, so a valid session on a browser that has never
   * unlocked genuinely has no name and no email.
   *
   * These tests are written for what the component REFUSES to draw. A happy-path
   * test passes with the guard deleted.
   */
  // The avatar slot (PUL-21): an app passes its <Avatar>; Facet core renders it
  // in place of the person icon and stays free of the avatar renderer.
  describe('the avatar slot', () => {
    const avatar = <img data-testid="avatar" alt="" width={28} height={28} />
    it('replaces the icon in the icon-only header trigger', () => {
      render(<UserMenu auth={makeAuth()} LinkComponent={LinkComponent} compact avatar={avatar} />)
      const trigger = screen.getByRole('button')
      expect(trigger.querySelector('[data-testid="avatar"]')).not.toBeNull()
      expect(trigger.querySelector('svg')).toBeNull()
    })
    it('replaces the icon in the labelled compact row and the default trigger', () => {
      const { unmount } = render(<UserMenu auth={makeAuth()} LinkComponent={LinkComponent} compact avatar={avatar}><span>Ada</span></UserMenu>)
      expect(screen.getByTestId('avatar')).toBeTruthy()
      unmount()
      render(<UserMenu auth={makeAuth()} LinkComponent={LinkComponent} avatar={avatar} />)
      expect(screen.getByTestId('avatar')).toBeTruthy()
    })
    it('keeps the person icon when no avatar is passed', () => {
      render(<UserMenu auth={makeAuth()} LinkComponent={LinkComponent} compact />)
      expect(screen.getByRole('button').querySelector('svg')).not.toBeNull()
    })
  })

  describe('the identity slot', () => {
    const unnamed = () => makeAuth({ user: { display_name: '', email: '' } } as Partial<AuthState>)

    it('shows the name and the address when it has them', async () => {
      const u = userEvent.setup()
      render(<UserMenu auth={makeAuth()} LinkComponent={LinkComponent} />)
      await u.click(screen.getByRole('button'))
      expect(screen.getByText('Signed in as')).toBeTruthy()
      expect(screen.getAllByText('ada@ciphera.net').length).toBeGreaterThan(0)
    })

    // 🔴 THE BUG. A label is a claim; with nothing under it, it is a claim the
    // component cannot support.
    it('draws NOTHING — not even the label — when it cannot name the session', async () => {
      const u = userEvent.setup()
      render(<UserMenu auth={unnamed()} LinkComponent={LinkComponent} />)
      await u.click(screen.getByRole('button'))
      expect(screen.queryByText('Signed in as')).toBeNull()
      // and the rest of the menu is untouched
      expect(screen.getByText('Sign Out')).toBeTruthy()
    })

    it('shows the consumer’s words instead, when it is given some', async () => {
      const u = userEvent.setup()
      render(
        <UserMenu
          auth={unnamed()}
          LinkComponent={LinkComponent}
          unidentifiedLabel="Encrypted on this device"
        />,
      )
      await u.click(screen.getByRole('button'))
      expect(screen.getByText('Encrypted on this device')).toBeTruthy()
      // ⚠️ and NOT alongside the label it replaces — one identity block, ever.
      expect(screen.queryByText('Signed in as')).toBeNull()
    })

    // ⚠️ The consumer's words are a FALLBACK, never an addition. An app that
    // passes one must not have it appear next to a real name.
    it('ignores the fallback when the session CAN be named', async () => {
      const u = userEvent.setup()
      render(
        <UserMenu auth={makeAuth()} LinkComponent={LinkComponent} unidentifiedLabel="Encrypted on this device" />,
      )
      await u.click(screen.getByRole('button'))
      expect(screen.queryByText('Encrypted on this device')).toBeNull()
      expect(screen.getByText('Signed in as')).toBeTruthy()
    })

    // 🔑 A whitespace-only name is not a name. `display_name` was already
    // trimmed and `email` was not, so the two fields disagreed about what
    // "present" meant.
    it('treats whitespace as absent, in BOTH fields', async () => {
      const u = userEvent.setup()
      render(
        <UserMenu
          auth={makeAuth({ user: { display_name: '   ', email: '  ' } } as Partial<AuthState>)}
          LinkComponent={LinkComponent}
        />,
      )
      await u.click(screen.getByRole('button'))
      expect(screen.queryByText('Signed in as')).toBeNull()
    })

    it('shows an address with no name, and a name with no address', async () => {
      const u = userEvent.setup()
      const { unmount } = render(
        <UserMenu auth={makeAuth({ user: { display_name: '', email: 'ada@ciphera.net' } } as Partial<AuthState>)} LinkComponent={LinkComponent} />,
      )
      await u.click(screen.getByRole('button'))
      expect(screen.getByText('Signed in as')).toBeTruthy()
      unmount()

      render(
        <UserMenu auth={makeAuth({ user: { display_name: 'Ada Lovelace', email: '' } } as Partial<AuthState>)} LinkComponent={LinkComponent} />,
      )
      const [trigger] = screen.getAllByRole('button')
      await u.click(trigger as HTMLElement)
      expect(screen.getByText('Signed in as')).toBeTruthy()
    })
  })

  it('renders Sign in link in the unauthenticated state', () => {
    const auth = { user: null, loading: false, logout: vi.fn() } as unknown as AuthState
    render(<UserMenu auth={auth} LinkComponent={LinkComponent} />)
    expect(screen.getByText('Sign in')).toBeTruthy()
    expect(screen.getByText('Sign up')).toBeTruthy()
  })

  it('dropdown panel has rounded-none and no backdrop-blur class', async () => {
    const user = userEvent.setup()
    render(<UserMenu auth={makeAuth()} LinkComponent={LinkComponent} />)
    await user.click(screen.getByRole('button'))
    const panel = document.body.querySelector('[class*="w-64"]')
    expect(panel).toBeTruthy()
    expect(panel!.className).toContain('rounded-none')
    expect(panel!.className).not.toMatch(/rounded-xl|rounded-lg|rounded-md/)
    expect(panel!.className).not.toMatch(/backdrop-blur/)
    expect(panel!.className).not.toMatch(/backdrop-saturate/)
  })

  it('loading state skeleton has rounded-none', () => {
    const auth = { user: null, loading: true, logout: vi.fn() } as unknown as AuthState
    const { container } = render(<UserMenu auth={auth} LinkComponent={LinkComponent} />)
    const skeleton = container.firstChild as HTMLElement
    expect(skeleton.className).toContain('rounded-none')
    expect(skeleton.className).not.toContain('rounded-full')
  })

  // endItems (Pulse Theme switch, 24-09-2026): last in the nav group, and a
  // click inside must NOT close the menu, or an inline switch vanishes mid-use.
  it('renders endItems after Settings and keeps the menu open when one is clicked', async () => {
    const user = userEvent.setup()
    const onPick = vi.fn()
    render(
      <UserMenu
        auth={makeAuth()}
        LinkComponent={LinkComponent}
        onOpenSettings={() => {}}
        endItems={<button type="button" onClick={onPick}>Theme switch</button>}
      />
    )
    await user.click(screen.getByRole('button'))
    const settings = screen.getByRole('button', { name: /settings/i })
    const end = screen.getByRole('button', { name: 'Theme switch' })
    expect(settings.compareDocumentPosition(end) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy()
    const signOut = screen.getByText('Sign Out')
    expect(end.compareDocumentPosition(signOut) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy()
    await user.click(end)
    expect(onPick).toHaveBeenCalledOnce()
    expect(screen.getByText('Sign Out')).toBeInTheDocument()
  })
})

// The container's words belong to the app (Pulse: "Teams"), and the heading is
// chrome, so it must never be set in monospace (Design principles: mono is for
// code). Defaults stay the historical words so existing consumers are unchanged.
describe('UserMenu organization labels', () => {
  const orgs = [{ organization_id: 'org-1', organization_name: 'Acme' }]

  async function openMenu(props: Partial<React.ComponentProps<typeof UserMenu>> = {}) {
    const user = userEvent.setup()
    render(
      <UserMenu
        auth={makeAuth()}
        LinkComponent={LinkComponent}
        orgs={orgs}
        activeOrgId="org-1"
        onSwitchOrganization={vi.fn()}
        onCreateOrganization={vi.fn()}
        onOpenOrgSettings={vi.fn()}
        allowPersonalOrganization={false}
        {...props}
      />,
    )
    await user.click(screen.getByRole('button'))
  }

  it('renders the historical words when no labels are passed', async () => {
    await openMenu()
    expect(screen.getByText('Organizations')).toBeTruthy()
    expect(screen.getByText('Create Organization')).toBeTruthy()
    expect(screen.getByText('Organization Settings')).toBeTruthy()
  })

  it("renders the app's words when labels are passed", async () => {
    await openMenu({ organizationLabels: { heading: 'Teams', create: 'Create team', settings: 'Team settings' } })
    expect(screen.getByText('Teams')).toBeTruthy()
    expect(screen.getByText('Create team')).toBeTruthy()
    expect(screen.getByText('Team settings')).toBeTruthy()
    expect(screen.queryByText('Organizations')).toBeNull()
    expect(screen.queryByText('Create Organization')).toBeNull()
    expect(screen.queryByText('Organization Settings')).toBeNull()
  })

  it('keeps any label it was not given at its default', async () => {
    await openMenu({ organizationLabels: { heading: 'Teams' } })
    expect(screen.getByText('Teams')).toBeTruthy()
    expect(screen.getByText('Create Organization')).toBeTruthy()
    expect(screen.getByText('Organization Settings')).toBeTruthy()
  })

  it('does not set the section heading in monospace', async () => {
    await openMenu({ organizationLabels: { heading: 'Teams' } })
    expect(screen.getByText('Teams').className).not.toContain('font-mono')
  })
})

describe('UserMenu leading items', () => {
  it('renders leading items first, above the navigation group, and closes on click', async () => {
    const user = userEvent.setup()
    const onInvite = vi.fn()
    render(
      <UserMenu
        auth={makeAuth()}
        LinkComponent={LinkComponent}
        leadingItems={<button onClick={onInvite}>Invite people</button>}
      />,
    )
    await user.click(screen.getByRole('button'))
    const invite = screen.getByText('Invite people')
    const dashboard = screen.getByText('Dashboard')
    // Document order: the leading item comes before the Dashboard link.
    expect(invite.compareDocumentPosition(dashboard) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy()
    await user.click(invite)
    expect(onInvite).toHaveBeenCalledTimes(1)
    // The menu closes through an exit animation, so wait for the unmount.
    await waitFor(() => expect(screen.queryByText('Dashboard')).toBeNull())
  })

  it('renders nothing extra when no leading items are passed', async () => {
    const user = userEvent.setup()
    render(<UserMenu auth={makeAuth()} LinkComponent={LinkComponent} />)
    await user.click(screen.getByRole('button'))
    expect(screen.queryByText('Invite people')).toBeNull()
  })
})


// A MENU'S ROWS REACH ITS EDGES. The row under the pointer is painted across its
// whole box. With `px-1 py-1` on every section, that box floated 4 px inside the
// menu: a strip of the menu's ground on every side of the highlight, and over the
// first row and under the last. A section holds no padding now and a row brings
// its own; what is not a row keeps its own room.
//
// The mutations these kill: padding back on a section, a row back at `px-3`, the
// switcher's rows spaced apart again, the switcher's own border and margins, and
// the empty section between two hairlines.
describe("UserMenu: a menu's rows reach its edges", () => {
  const ORGS = [
    { organization_id: 'o1', organization_name: 'Ciphera', role: 'owner' },
    { organization_id: 'o2', organization_name: 'Second team', role: 'member' },
  ] as unknown as React.ComponentProps<typeof UserMenu>['orgs']

  async function openPanel(ui: React.ReactElement): Promise<HTMLElement> {
    const user = userEvent.setup()
    render(ui)
    await user.click(screen.getAllByRole('button')[0] as HTMLElement)
    const panel = document.body.querySelector('[class*="w-64"]')
    expect(panel).toBeTruthy()
    return panel as HTMLElement
  }
  /** A padding or a gap that would stand between a row and the menu's edge, or between two rows. */
  const holdsRoom = (el: Element) =>
    el.className.split(/\s+/).filter((token) => /^(p|px|py|pt|pb|pl|pr|space-y|gap|gap-y)-(?!0$)/.test(token.slice(token.lastIndexOf(':') + 1)))
  const rowsOf = (panel: HTMLElement) => Array.from(panel.querySelectorAll('a, button')) as HTMLElement[]

  const full = (
    <UserMenu
      auth={makeAuth()}
      LinkComponent={LinkComponent}
      leadingItems={<button className="px-4 py-2">Invite people</button>}
      orgs={ORGS}
      activeOrgId="o1"
      onSwitchOrganization={vi.fn()}
      onCreateOrganization={vi.fn()}
    />
  )

  it('holds no padding on the panel or on any of its sections', async () => {
    const panel = await openPanel(full)
    const sections = Array.from(panel.children)
    // Who is signed in, the leading items, the team switcher, the links, sign out.
    expect(sections.length).toBe(5)
    expect(holdsRoom(panel)).toEqual([])
    for (const section of sections) {
      expect(section.hasAttribute('data-menu-list')).toBe(true)
      expect(holdsRoom(section)).toEqual([])
    }
  })

  it('gives every row its own room, the same one, and no margin', async () => {
    const panel = await openPanel(full)
    const rows = rowsOf(panel)
    // Invite people; Personal, two teams and "create a team" in the switcher; Dashboard, team settings, Settings;
    // Sign Out.
    expect(rows.map((row) => (row.textContent ?? '').trim())).toEqual([
      'Invite people', 'Personal', 'Ciphera', 'Second team', 'Create Organization', 'Dashboard', 'Organization Settings', 'Settings', 'Sign Out',
    ])
    for (const row of rows) {
      expect(row.className, row.textContent ?? '').toContain('px-4 py-2')
      expect(row.className, row.textContent ?? '').not.toMatch(/(^|\s)m[tbyx]?-\d/)
    }
  })

  it('leaves the hairline after the switcher to the panel', async () => {
    const panel = await openPanel(full)
    const switcher = panel.children[2]?.firstElementChild as HTMLElement
    expect(switcher.textContent).toContain('Second team')
    // No border, padding or margin of its own: it was followed by two hairlines 12 px apart.
    expect(switcher.className).toBe('')
    expect(panel.className).toContain('divide-y')
  })

  it('draws no empty section', async () => {
    // Nobody to invite and no team: who is signed in, the links, sign out. A fourth, empty one stood between
    // two hairlines.
    const panel = await openPanel(<UserMenu auth={makeAuth()} LinkComponent={LinkComponent} />)
    const sections = Array.from(panel.children)
    expect(sections.length).toBe(3)
    for (const section of sections) expect(section.childElementCount).toBeGreaterThan(0)
  })
})
