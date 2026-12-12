'use client'

import { useState, useRef, useEffect, useCallback } from 'react'
import { createPortal } from 'react-dom'
import { motion, AnimatePresence } from 'framer-motion'
import { LogOutIcon, UserIcon, SettingsIcon, LayoutDashboardIcon, ChevronDownIcon, BoxIcon } from '../icons'
import { AuthState, LinkComponentType } from '../types'
import OrganizationSwitcher, { type OrganizationSwitcherLabels } from './OrganizationSwitcher'

interface UserMenuProps {
  auth: AuthState;
  LinkComponent: LinkComponentType;
  orgs?: any[];
  activeOrgId?: string | null;
  onSwitchOrganization?: (orgId: string | null) => void;
  onCreateOrganization?: () => void;
  createOrgHref?: string;
  allowPersonalOrganization?: boolean;
  /**
   * The words the menu uses for the app's container: the switcher's heading and
   * create action, and the settings entry. They belong to the app (Pulse calls
   * it a team). Every field is optional and defaults to the historical words
   * ("Organizations", "Create Organization", "Organization Settings").
   */
  organizationLabels?: OrganizationSwitcherLabels & {
    /** The settings entry shown for the active organization. Default "Organization Settings". */
    settings?: string;
  };
  /** Dashboard link href (e.g. "/dashboard" for app dashboard, "/" for marketing home). Defaults to "/". */
  dashboardHref?: string;
  /** Custom items rendered after the Dashboard link. Any click inside them closes the menu. */
  customItems?: React.ReactNode;
  /**
   * Items rendered FIRST in the menu, in the organization slot above the
   * navigation group, separated from it the same way the switcher is. Pulse
   * uses it for "Invite people" when someone works alone and the switcher is
   * not shown. Any click inside them closes the menu.
   */
  leadingItems?: React.ReactNode;
  /**
   * Items rendered LAST in the navigation group, after Settings and just above
   * Sign Out (Pulse's Theme switch, 24-09-2026). Unlike `customItems` they are
   * NOT wrapped in a close-on-click element: an inline control (a segmented
   * switch) must be able to change a value without the menu vanishing under
   * the pointer. Close it yourself if an item navigates.
   */
  endItems?: React.ReactNode;
  /** When provided, calls this instead of navigating to /settings. Used to open SettingsModal. */
  onOpenSettings?: () => void;
  /** When provided, calls this instead of navigating to /org-settings. */
  onOpenOrgSettings?: () => void;
  /** Icon-only mode — hides name and chevron. Useful for sidebar placement. */
  compact?: boolean;
  /** Where the dropdown opens relative to the trigger. Default: 'bottom' (header). Use 'right' for sidebar (uses fixed positioning to escape overflow:hidden). */
  anchor?: 'bottom' | 'right';
  /** Optional label content rendered after the icon (useful for sidebar variant with fading labels). */
  children?: React.ReactNode;
  /**
   * What to show in the identity slot when the session CANNOT be named.
   *
   * 🔴 THIS COMPONENT MUST NEVER PRINT A LABEL WITH NOTHING UNDER IT. Under
   * zero-knowledge identity the address lives in a client-side vault, so an app
   * can hold a perfectly valid session and still have no name and no email for
   * it — a browser that has never unlocked, a private window, blocked site data.
   * Pulse shipped exactly that: "Signed in as" over two empty rows.
   *
   * ⚠️ THE WORDS BELONG TO THE CONSUMER, NOT TO FACET. Only the app knows WHY it
   * cannot name somebody and what they can do about it, and a design system that
   * invents copy about a product concept it does not own is copy that goes stale
   * where nobody looks. Facet owns the STRUCTURE and guarantees the honest
   * default: pass nothing and the block is simply not rendered, which is always
   * correct.
   *
   * ⚠️ Pass it only once the app KNOWS it cannot name the person. Passing it
   * while a vault read is still in flight makes this line flash before the real
   * name arrives — the exact defect Pulse spent 11-09-2026 removing from its
   * own settings screen.
   */
  unidentifiedLabel?: React.ReactNode;
  /**
   * The signed-in person's avatar, in place of the generic person icon — pass a
   * `<Avatar>` from `@ciphera-net/facet-avatar`, sized to the slot (28px in every
   * variant). Facet core does not render avatars itself, so an app adopts them
   * without depending on the avatar renderer. Omitted: the person icon, as before.
   */
  avatar?: React.ReactNode;
}

export default function UserMenu({
  auth,
  LinkComponent: Link,
  orgs = [],
  activeOrgId = null,
  onSwitchOrganization,
  onCreateOrganization,
  createOrgHref,
  allowPersonalOrganization = true,
  organizationLabels,
  dashboardHref = '/',
  customItems,
  leadingItems,
  endItems,
  onOpenSettings,
  onOpenOrgSettings,
  compact = false,
  anchor = 'bottom',
  children,
  unidentifiedLabel,
  avatar,
}: UserMenuProps) {
  const { user, loading, logout } = auth
  const [isOpen, setIsOpen] = useState(false)
  const menuRef = useRef<HTMLDivElement>(null)
  const panelRef = useRef<HTMLDivElement>(null)
  const buttonRef = useRef<HTMLButtonElement>(null)
  const [fixedPos, setFixedPos] = useState<{ left: number; top: number } | null>(null)

  /**
   * 🔑 DERIVED ONCE, AND TRIMMED. A whitespace-only display name is not a name;
   * `display_name` was already trimmed before use and `email` was not, so the
   * two fields disagreed about what "present" meant. They agree now.
   */
  const displayName = user?.display_name?.trim() || ''
  const email = user?.email?.trim() || ''
  const identityKnown = Boolean(displayName || email)

  const updatePosition = useCallback(() => {
    if (!buttonRef.current) return
    const rect = buttonRef.current.getBoundingClientRect()
    if (anchor === 'right') {
      let top = rect.top
      if (panelRef.current) {
        const maxTop = window.innerHeight - panelRef.current.offsetHeight - 8
        top = Math.min(top, Math.max(8, maxTop))
      }
      setFixedPos({ left: rect.right + 8, top })
    } else {
      const left = Math.max(8, rect.right - 256)
      let top = rect.bottom + 8
      if (panelRef.current) {
        const maxTop = window.innerHeight - panelRef.current.offsetHeight - 8
        top = Math.min(top, Math.max(8, maxTop))
      }
      setFixedPos({ left, top })
    }
  }, [anchor])

  useEffect(() => {
    function handleClickOutside(event: MouseEvent) {
      const target = event.target as Node
      if (
        menuRef.current && !menuRef.current.contains(target) &&
        (!panelRef.current || !panelRef.current.contains(target))
      ) {
        setIsOpen(false)
      }
    }
    document.addEventListener('mousedown', handleClickOutside)
    return () => document.removeEventListener('mousedown', handleClickOutside)
  }, [])

  useEffect(() => {
    if (isOpen) {
      updatePosition()
      requestAnimationFrame(() => updatePosition())
    }
  }, [isOpen, updatePosition])

  if (loading) {
    return (
      <div className="h-9 w-9 animate-pulse rounded-none bg-neutral-800" />
    )
  }

  if (user) {
    const dropdown = (
      <AnimatePresence>
        {isOpen && (
          <motion.div
            ref={panelRef}
            initial={{ opacity: 0, y: 10, scale: 0.95 }}
            animate={{ opacity: 1, y: 0, scale: 1 }}
            exit={{ opacity: 0, y: 10, scale: 0.95 }}
            transition={{ duration: 0.15 }}
            className={`facet-glass w-64 divide-y divide-white/[0.06] rounded-none border focus:outline-none overflow-hidden fixed z-50 ${
              anchor === 'right' ? 'origin-top-left' : 'origin-top-right'
            }`}
            style={fixedPos ? { left: fixedPos.left, top: fixedPos.top } : undefined}
          >
            {/* 🔴 THE IDENTITY SLOT RENDERS ONLY WHEN IT HAS A REFERENT.
                "Signed in as" is a LABEL, and a label with nothing under it is
                a claim the component cannot support. `user.email` used to be
                printed unguarded — `display_name` was guarded and it was not —
                so a zero-knowledge session with no vault key drew the label
                over two empty rows. Reported on Pulse, 11-09-2026.

                Three states, and each has exactly one honest rendering:
                  named        → the name and/or the address
                  unnameable   → whatever the CONSUMER says (it knows why)
                  neither      → nothing at all, which is always correct */}
            {/* A MENU'S ROWS REACH ITS EDGES. A section holds no padding of its own: the row under the pointer is
                painted across its whole box, and with `px-1 py-1` on every section that box floated 4 px inside
                the menu, a strip of the menu's ground on every side of the highlight. A row's own `px-4` puts its
                text where `px-1` and `px-3` had put it. What is not a row (the "Signed in as" block, the team
                switcher's heading) keeps its own room. */}
            {identityKnown ? (
              <div data-menu-list="">
                <div className="px-4 py-3 text-xs text-muted-foreground">
                  Signed in as <br />
                  {displayName && (
                    <span className="font-medium text-foreground truncate block">{displayName}</span>
                  )}
                  {email && (
                    <span className="font-medium text-foreground truncate block">{email}</span>
                  )}
                </div>
              </div>
            ) : unidentifiedLabel ? (
              <div data-menu-list="">
                <div className="px-4 py-3 text-xs text-muted-foreground">{unidentifiedLabel}</div>
              </div>
            ) : null}

            {/* Each of the two is a section of its own, drawn only when it has something in it, so the panel's
                `divide-y` puts ONE hairline between any two sections. In one padded wrapper, each closed by a
                border of its own, the switcher was followed by two hairlines 12 px apart, and a menu with
                neither drew an empty padded strip between two hairlines. */}
            {leadingItems && (
              <div data-menu-list="" onClick={() => setIsOpen(false)}>
                {leadingItems}
              </div>
            )}
            {orgs.length > 0 && onSwitchOrganization && (
              <div data-menu-list="">
                <OrganizationSwitcher
                    orgs={orgs}
                    activeOrgId={activeOrgId}
                    onSwitch={onSwitchOrganization}
                    onCreate={onCreateOrganization}
                    createHref={createOrgHref}
                    allowPersonalOrganization={allowPersonalOrganization}
                    labels={organizationLabels}
                />
              </div>
            )}

            <div data-menu-list="">
              <Link
                href={dashboardHref}
                onClick={() => setIsOpen(false)}
                className="group flex w-full items-center gap-2 rounded-none px-4 py-2 text-sm text-muted-foreground hover:bg-white/[0.06]"
              >
                <LayoutDashboardIcon className="h-4 w-4 text-muted-foreground group-hover:text-foreground" />
                Dashboard
              </Link>
              {customItems && (
                <div onClick={() => setIsOpen(false)}>
                  {customItems}
                </div>
              )}
              {activeOrgId && (
                onOpenOrgSettings ? (
                  <button
                    onClick={() => {
                      setIsOpen(false)
                      onOpenOrgSettings()
                    }}
                    className="group flex w-full items-center gap-2 rounded-none px-4 py-2 text-sm text-muted-foreground hover:bg-white/[0.06]"
                  >
                    <BoxIcon className="h-4 w-4 text-muted-foreground group-hover:text-foreground" />
                    {organizationLabels?.settings ?? 'Organization Settings'}
                  </button>
                ) : (
                  <Link
                    href="/org-settings"
                    onClick={() => setIsOpen(false)}
                    className="group flex w-full items-center gap-2 rounded-none px-4 py-2 text-sm text-muted-foreground hover:bg-white/[0.06]"
                  >
                    <BoxIcon className="h-4 w-4 text-muted-foreground group-hover:text-foreground" />
                    {organizationLabels?.settings ?? 'Organization Settings'}
                  </Link>
                )
              )}
              {onOpenSettings ? (
                <button
                  onClick={() => {
                    setIsOpen(false)
                    onOpenSettings()
                  }}
                  className="group flex w-full items-center gap-2 rounded-none px-4 py-2 text-sm text-muted-foreground hover:bg-white/[0.06]"
                >
                  <SettingsIcon className="h-4 w-4 text-muted-foreground group-hover:text-foreground" />
                  Settings
                </button>
              ) : (
                <Link
                  href="/settings"
                  onClick={() => setIsOpen(false)}
                  className="group flex w-full items-center gap-2 rounded-none px-4 py-2 text-sm text-muted-foreground hover:bg-white/[0.06]"
                >
                  <SettingsIcon className="h-4 w-4 text-muted-foreground group-hover:text-foreground" />
                  Settings
                </Link>
              )}
              {endItems}
            </div>

            <div data-menu-list="">
              <button
                onClick={() => {
                  setIsOpen(false)
                  logout()
                }}
                className="group flex w-full items-center gap-2 rounded-none px-4 py-2 text-sm text-red-400 hover:bg-red-900/20"
              >
                <LogOutIcon className="h-4 w-4 opacity-70" />
                Sign Out
              </button>
            </div>
          </motion.div>
        )}
      </AnimatePresence>
    )

    // `compact` covers two different placements. With a label it is a sidebar
    // ROW (full width, 28px icon slot, matching the nav links beside it);
    // without one it is a lone icon button in a header cluster, where it has to
    // match the other ghost icons rather than keep the row's taller metric.
    const iconOnly = compact && !children

    return (
      <div className="relative" ref={menuRef}>
        <button
          ref={buttonRef}
          onClick={() => setIsOpen(!isOpen)}
          className={
            // hover:bg-white/[0.06], not neutral-800: the compact trigger sits in app
            // chrome next to ghost buttons (notification bell, sidebar toggle) that all
            // hover with the translucent overlay — a solid neutral-800 reads as a
            // different, lighter grey on the same bar. The bordered variant below keeps
            // neutral-800: it hovers from a filled bg-card base, not from transparent.
            iconOnly
              // Icon-only compact (a header cluster, beside the notification bell):
              // the SAME 36px box the bell uses, so the two hover targets are one
              // shape. The labelled recipe below is a sidebar ROW — w-full with a
              // 28px icon slot — and in a header it rendered 48x44 against the
              // bell's 36x36, which is the mismatched, taller grey.
              ? 'relative flex h-11 w-11 items-center justify-center p-2 rounded-none text-muted-foreground hover:text-foreground hover:bg-white/[0.06] transition-colors md:h-auto md:w-auto'
              : compact
                ? 'flex items-center gap-2.5 rounded-none px-2.5 py-2 text-sm font-medium text-muted-foreground hover:text-foreground hover:bg-white/[0.06] w-full overflow-hidden transition-colors'
                : 'flex items-center gap-2 rounded-none border border-border bg-card p-1 pl-2 pr-3 text-sm font-medium text-muted-foreground transition-colors hover:bg-neutral-800'
          }
        >
          {iconOnly ? (
            avatar ?? <UserIcon className="h-5 w-5" />
          ) : compact ? (
            <>
              <span className="w-7 h-7 flex items-center justify-center shrink-0">
                {avatar ?? <UserIcon className="h-[18px] w-[18px]" />}
              </span>
              {children}
            </>
          ) : (
            <>
              {avatar ? (
                <span className="flex h-7 w-7 shrink-0 items-center justify-center">{avatar}</span>
              ) : (
                <div className="flex h-7 w-7 items-center justify-center rounded-full bg-neutral-800 text-muted-foreground">
                  <UserIcon className="h-4 w-4" />
                </div>
              )}
              <span className="hidden sm:block max-w-[100px] truncate">{user.display_name?.trim() || user.email?.split('@')[0]}</span>
              <ChevronDownIcon className={`h-4 w-4 text-neutral-400 transition-transform ${isOpen ? 'rotate-180' : ''}`} />
            </>
          )}
        </button>

        {typeof document !== 'undefined'
          ? createPortal(dropdown, document.body)
          : dropdown}
      </div>
    )
  }

  return (
    <div className="flex items-center gap-3">
      <Link
        href="/login"
        className="text-sm font-medium text-muted-foreground hover:text-foreground px-4 py-2 rounded-none hover:bg-neutral-800 transition-all duration-200"
      >
        Sign in
      </Link>
      <Link
        href="/signup"
        className="btn-primary text-sm px-5 py-2.5"
      >
        Sign up
      </Link>
    </div>
  )
}
