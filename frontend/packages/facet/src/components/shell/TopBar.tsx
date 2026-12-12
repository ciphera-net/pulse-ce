"use client";

import type { ReactNode } from "react";
import { cn } from "../../utils/cn";
import { SidebarIcon } from "../../icons";

export interface TopBarProps {
  /** Far left, before the breadcrumb — conventionally the rail toggle. */
  leading?: ReactNode;
  breadcrumb?: ReactNode;
  /** Right cluster: status, notifications, user menu. */
  actions?: ReactNode;
  className?: string;
}

/**
 * The desktop chrome bar above the content panel.
 *
 * Hidden below `md`, where {@link AppShell}'s `mobileHeader` takes over — a
 * phone has no room for a breadcrumb trail and needs a menu button instead.
 */
export function TopBar({ leading, breadcrumb, actions, className }: TopBarProps) {
  return (
    <div
      className={cn(
        "hidden shrink-0 items-center justify-between px-3 pb-1 pt-1.5 md:flex",
        className,
      )}
    >
      <div className="flex min-w-0 items-center gap-1.5">
        {leading}
        {breadcrumb}
      </div>
      {actions ? <div className="flex items-center gap-1">{actions}</div> : null}
    </div>
  );
}

export interface SidebarToggleProps {
  collapsed: boolean;
  onToggle: () => void;
  className?: string;
}

/**
 * The rail collapse control. Every shell consumer needs one, and hand-rolling
 * it is how the label ends up saying the state rather than the action.
 *
 * 🔴 ONE GLYPH, AND THE STATE IS CARRIED BY `weight`. Do not go back to swapping
 * between two icons.
 *
 * This used to render CollapseRightIcon when collapsed and CollapseLeftIcon when
 * open — two different Phosphor guillemets whose SHAPE changed on every toggle.
 * Pulse has always drawn the same `SidebarSimple` pictogram in the same position
 * and varied only its fill (`regular` collapsed, `fill` open), so the two
 * products disagreed on the most-clicked control in the chrome. Matching Pulse
 * is the point: an operator moving between them should not have to re-learn a
 * button. Corrected 27-08-2026 from a side-by-side capture.
 */
export function SidebarToggle({ collapsed, onToggle, className }: SidebarToggleProps) {
  return (
    <button
      type="button"
      onClick={onToggle}
      aria-label={collapsed ? "Expand sidebar" : "Collapse sidebar"}
      aria-expanded={!collapsed}
      className={cn(
        // No `duration-fast` here, deliberately: Pulse's button is bare
        // `transition-colors ease-apple`, and the extra duration made Warden's
        // hover resolve on a different curve length than the same button in Pulse.
        "flex h-9 w-9 items-center justify-center rounded-none text-neutral-400 transition-colors ease-apple hover:bg-white/[0.06] hover:text-white",
        className,
      )}
    >
      <SidebarIcon
        className="h-5 w-5"
        weight={collapsed ? "regular" : "fill"}
        aria-hidden="true"
      />
    </button>
  );
}

export default TopBar;
