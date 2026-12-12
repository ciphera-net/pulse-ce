"use client";

import {
  cloneElement,
  isValidElement,
  useEffect,
  useId,
  useRef,
  type ReactNode,
} from "react";
import { AnimatePresence, motion } from "framer-motion";
import { cn } from "../../utils/cn";
import { DURATION_BASE, DURATION_SLOW, EASE_APPLE, EASE_CSS_DEFAULT } from "../../motion";
import { XIcon } from "../../icons";

export interface AppShellProps {
  /** The desktop rail. Hidden below `md`. */
  sidebar?: ReactNode;
  /**
   * Drawer contents below `md`. Defaults to `sidebar` with `fluid` forced on,
   * so the fallback is a full-width drawer rather than a collapsed icon strip.
   */
  mobileSidebar?: ReactNode;
  /** Desktop chrome bar — see {@link TopBar}. */
  topBar?: ReactNode;
  /** Mobile chrome bar, carrying the menu button. The shell hides it above `md`. */
  mobileHeader?: ReactNode;
  children: ReactNode;
  mobileOpen?: boolean;
  onMobileOpenChange?: (open: boolean) => void;
  /** Heading on the mobile drawer, and its accessible name. */
  mobileTitle?: string;
  /**
   * Changing this replays the content enter transition — pass the pathname so
   * a navigation animates and a data refresh does not.
   */
  contentKey?: string;
  className?: string;
}

/**
 * The application frame: rail, chrome bar, and an inset content panel.
 *
 * Presentational and router-agnostic. It owns three things — the mobile
 * drawer's behaviour, the content panel's enter transition, and the breakpoint
 * at which each chrome bar appears.
 *
 * Height is `100dvh`, not `100vh`: on mobile Safari and Chrome `vh` is the
 * LARGEST viewport, with browser chrome retracted, so a `100vh` frame puts its
 * bottom edge permanently underneath the toolbar and the last row of any page
 * is unreachable. On desktop the two are identical.
 */
export function AppShell({
  sidebar,
  mobileSidebar,
  topBar,
  mobileHeader,
  children,
  mobileOpen = false,
  onMobileOpenChange,
  mobileTitle = "Navigation",
  contentKey,
  className,
}: AppShellProps) {
  const titleId = useId();
  const closeRef = useRef<HTMLButtonElement>(null);
  const openerRef = useRef<HTMLElement | null>(null);

  // Falling back to the desktop rail verbatim would render it at its COLLAPSED
  // width inside the drawer — a 64px icon strip in a 288px panel, named only by
  // tooltips that never open on touch.
  const drawer =
    mobileSidebar ??
    (isValidElement(sidebar)
      ? cloneElement(sidebar as React.ReactElement<{ fluid?: boolean }>, { fluid: true })
      : sidebar);

  const closeMobile = () => onMobileOpenChange?.(false);

  useEffect(() => {
    if (!mobileOpen || !drawer) return;
    openerRef.current = document.activeElement as HTMLElement | null;
    // Move focus into the drawer, or the next Tab lands in the content behind
    // the scrim — visible to the keyboard, unreachable to the mouse.
    closeRef.current?.focus();
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape") {
        e.stopPropagation();
        closeMobile();
      }
    };
    document.addEventListener("keydown", onKeyDown);
    return () => {
      document.removeEventListener("keydown", onKeyDown);
      openerRef.current?.focus?.();
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [mobileOpen, !!drawer]);

  return (
    <div className={cn("flex h-[100dvh] overflow-hidden bg-neutral-950", className)}>
      {sidebar ? (
        <aside className="relative z-10 hidden shrink-0 flex-col overflow-hidden bg-transparent md:flex">
          {sidebar}
        </aside>
      ) : null}

      {/* framer-motion rather than tailwindcss-animate: that plugin is not part
          of the Facet preset, so its utilities would resolve to nothing in a
          consumer that has not installed it — and a drawer that silently never
          animates reads as a broken app, not a missing plugin. */}
      <AnimatePresence>
        {mobileOpen && drawer ? (
          <>
            <motion.div
              key="scrim"
              initial={{ opacity: 0 }}
              animate={{ opacity: 1 }}
              exit={{ opacity: 0 }}
              transition={{ duration: DURATION_BASE, ease: EASE_CSS_DEFAULT }}
              onClick={closeMobile}
              className="fixed inset-0 z-40 bg-black/30 md:hidden"
            />
            <motion.aside
              key="drawer"
              role="dialog"
              aria-modal="true"
              aria-labelledby={titleId}
              initial={{ x: "-100%" }}
              animate={{ x: 0 }}
              exit={{ x: "-100%" }}
              transition={{ duration: DURATION_BASE, ease: EASE_CSS_DEFAULT }}
              className="facet-glass-layer fixed inset-y-0 left-0 z-50 flex w-72 flex-col border-r md:hidden"
            >
              <div className="flex shrink-0 items-center justify-between border-b border-neutral-800/60 px-4 py-3">
                <span id={titleId} className="text-sm font-semibold text-foreground">
                  {mobileTitle}
                </span>
                <button
                  ref={closeRef}
                  type="button"
                  onClick={closeMobile}
                  aria-label="Close navigation"
                  className="p-1.5 text-neutral-400 transition-colors duration-fast ease-apple hover:text-neutral-300"
                >
                  <XIcon className="h-5 w-5" aria-hidden="true" />
                </button>
              </div>
              <div className="min-h-0 flex-1 overflow-hidden">{drawer}</div>
            </motion.aside>
          </>
        ) : null}
      </AnimatePresence>

      <div className="flex min-w-0 flex-1 flex-col">
        {topBar}
        {/* The right/bottom gutter is a DESKTOP inset balancing the rail on the
            left. Below `md` there is no rail, so the same margins render the
            panel lopsided and eat width a phone cannot spare. */}
        <div className="relative flex min-w-0 flex-1 flex-col overflow-hidden rounded-none border border-neutral-800 bg-neutral-950 md:mb-3 md:mr-3">
          {/* The shell owns the breakpoint, exactly as TopBar hides itself
              below md. Left to the consumer, a mobile bar renders at 1440px
              beside the TopBar with a menu button whose drawer is md:hidden —
              a visible control that does nothing. */}
          {mobileHeader ? <div className="md:hidden">{mobileHeader}</div> : null}
          <main id="main-content" tabIndex={-1} className="relative flex-1 overflow-y-auto overflow-x-hidden">
            {/* Top spacing lives INSIDE the scrolled content, never as padding
                on the scroll container: a sticky child pins below a scroller's
                padding while content scrolls visibly through the gap. */}
            <motion.div
              key={contentKey}
              initial={{ opacity: 0, y: 16 }}
              animate={{ opacity: 1, y: 0 }}
              transition={{ duration: DURATION_SLOW, ease: EASE_APPLE }}
              className="pt-4"
            >
              {children}
            </motion.div>
          </main>
        </div>
      </div>
    </div>
  );
}

export default AppShell;
