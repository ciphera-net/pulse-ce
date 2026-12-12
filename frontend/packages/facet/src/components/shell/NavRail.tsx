"use client";

import type { ComponentType, HTMLAttributes, ReactNode } from "react";
import { cn } from "../../utils/cn";
import { EASE_APPLE } from "../../motion";
import { SearchIcon } from "../../icons";
import { Tooltip } from "../Tooltip";
import type { LinkComponentType } from "../../types";

const EASE_APPLE_CSS = `cubic-bezier(${EASE_APPLE.join(", ")})`;

export const NAV_RAIL_EXPANDED_WIDTH = 256;
export const NAV_RAIL_COLLAPSED_WIDTH = 64;

type IconWeight = "thin" | "light" | "regular" | "bold" | "fill" | "duotone";
type NavIcon = ComponentType<{ className?: string; weight?: IconWeight }>;

export interface NavRailItem {
  label: string;
  href: string;
  icon?: NavIcon;
  /** Rendered in the icon slot instead of `icon` — a favicon, an avatar. */
  leading?: ReactNode;
  /** `prefix` keeps a section lit on its own sub-pages. Default `exact`. */
  match?: "exact" | "prefix";
  /** Keyboard hint, space separated (`"G D"`). Shown on hover, expanded only. */
  shortcut?: string;
  /** Opens in a new tab and is never marked active. */
  external?: boolean;
  /** Stable key when two items share a label. */
  key?: string;
}

export interface NavRailGroup {
  /** Omit for an unlabelled group; collapsed, every group shows a rule. */
  label?: string;
  items: NavRailItem[];
  key?: string;
}

export interface NavRailProps {
  groups: NavRailGroup[];
  /** Current route. The rail derives its own active state from this. */
  activePath: string;
  collapsed?: boolean;
  LinkComponent: LinkComponentType;
  /**
   * Brand block at the top. Pass a function to receive the rail's EFFECTIVE
   * collapsed state — `fluid` forces it false, so a drawer's header must not be
   * handed the desktop rail's own `collapsed` or it renders half-collapsed.
   */
  header?: ReactNode | ((state: { collapsed: boolean }) => ReactNode);
  /** Pinned to the bottom, above the rail's edge. Same function form as `header`. */
  footer?: ReactNode | ((state: { collapsed: boolean }) => ReactNode);
  /** Renders the search trigger that opens a command palette. */
  onOpenSearch?: () => void;
  searchLabel?: string;
  /** Key hint on the search trigger, space separated. */
  searchShortcut?: string;
  /**
   * Href the app is navigating TO. Lights that item immediately rather than
   * after the route commits, so a slow page does not look like a dead click.
   */
  pendingHref?: string | null;
  onNavigate?: (href: string) => void;
  /** Fired on any item click — closes the drawer on mobile. */
  onItemClick?: () => void;
  expandedWidth?: number;
  collapsedWidth?: number;
  /** Applied to the scrolling `<nav>` — tour anchors and test hooks live here. */
  navProps?: HTMLAttributes<HTMLElement>;
  /** Renders at full width with no collapse behaviour, for a mobile drawer. */
  fluid?: boolean;
  className?: string;
}

/** A label that fades rather than unmounting, so the row never reflows. */
function Label({ children, collapsed }: { children: ReactNode; collapsed: boolean }) {
  return (
    <span
      className="overflow-hidden whitespace-nowrap transition-opacity duration-fast ease-apple"
      style={{ opacity: collapsed ? 0 : 1 }}
    >
      {children}
    </span>
  );
}

function KeyHint({ keys }: { keys: string }) {
  return (
    <span className="ml-auto flex items-center gap-0.5">
      {keys.split(" ").filter(Boolean).map((key, i) => (
        <kbd
          key={`${key}-${i}`}
          className="inline-flex h-[18px] min-w-[18px] items-center justify-center rounded-none border border-neutral-700/50 bg-neutral-800/80 px-1 text-[10px] font-medium leading-none text-neutral-500"
        >
          {key}
        </kbd>
      ))}
    </span>
  );
}

function isActive(item: NavRailItem, path: string | null): boolean {
  if (!path || item.external) return false;
  if (item.match !== "prefix") return path === item.href;
  // Boundary-aware: a bare startsWith lights `/users` on `/users-archive`,
  // stamping aria-current on two links at once.
  if (path === item.href) return true;
  const base = item.href.endsWith("/") ? item.href : `${item.href}/`;
  return path.startsWith(base);
}

/** "⌘ K" -> "Meta+K", for aria-keyshortcuts, which wants key names not glyphs. */
function toKeyShortcuts(hint: string | undefined): string | undefined {
  if (!hint || !hint.trim()) return undefined;
  return hint
    .trim()
    .split(/\s+/)
    .map((k) => (k === "⌘" ? "Meta" : k === "⌥" ? "Alt" : k === "⇧" ? "Shift" : k === "⌃" ? "Control" : k))
    .join("+");
}

function NavLink({
  item,
  collapsed,
  active,
  LinkComponent: Link,
  onNavigate,
  onItemClick,
}: {
  item: NavRailItem;
  collapsed: boolean;
  active: boolean;
  LinkComponent: LinkComponentType;
  onNavigate?: (href: string) => void;
  onItemClick?: () => void;
}) {
  const Icon = item.icon;

  const link = (
    <Link
      href={item.href}
      onClick={() => {
        onNavigate?.(item.href);
        onItemClick?.();
      }}
      {...(item.external ? { target: "_blank", rel: "noopener noreferrer" } : {})}
      aria-current={active ? "page" : undefined}
      className={cn(
        "group/nav flex items-center gap-2.5 overflow-hidden rounded-none px-2.5 py-2 text-sm font-medium transition-all duration-fast ease-apple",
        active
          ? "bg-brand-orange/10 text-brand-orange"
          : "text-neutral-400 hover:translate-x-0.5 hover:bg-white/[0.06] hover:text-white",
      )}
    >
      <span className="flex h-7 w-7 shrink-0 items-center justify-center overflow-hidden">
        {item.leading ??
          (Icon ? (
            <Icon className="h-[18px] w-[18px]" weight={active ? "fill" : "regular"} />
          ) : null)}
      </span>
      <Label collapsed={collapsed}>{item.label}</Label>
      {!collapsed && item.shortcut ? (
        <span className="ml-auto opacity-0 transition-opacity duration-fast ease-apple group-hover/nav:opacity-100">
          <KeyHint keys={item.shortcut} />
        </span>
      ) : null}
    </Link>
  );

  // Collapsed, the label is invisible — the tooltip is the only thing naming
  // the destination, so it is not decoration here.
  if (collapsed) {
    return (
      <Tooltip content={item.label} side="right" align="center" delayDuration={100} className="z-[100]">
        {link}
      </Tooltip>
    );
  }
  return link;
}

/**
 * The collapsible navigation rail.
 *
 * Purely presentational: it holds no route state, fetches nothing, and derives
 * active styling from the `activePath` it is handed. Collapse state comes from
 * the `collapsed` prop — pair it with {@link SidebarProvider} to persist.
 */
export function NavRail({
  groups,
  activePath,
  collapsed = false,
  LinkComponent,
  header,
  footer,
  onOpenSearch,
  searchLabel = "Search...",
  searchShortcut = "⌘ K",
  pendingHref = null,
  onNavigate,
  onItemClick,
  expandedWidth = NAV_RAIL_EXPANDED_WIDTH,
  collapsedWidth = NAV_RAIL_COLLAPSED_WIDTH,
  navProps,
  fluid = false,
  className,
}: NavRailProps) {
  const c = fluid ? false : collapsed;
  const slot = (s: ReactNode | ((state: { collapsed: boolean }) => ReactNode)) =>
    typeof s === "function" ? s({ collapsed: c }) : s;

  return (
    <div
      className={cn("flex h-full flex-col overflow-hidden", className)}
      style={
        fluid
          ? undefined
          : {
              width: c ? collapsedWidth : expandedWidth,
              transition: `width 250ms ${EASE_APPLE_CSS}`,
            }
      }
    >
      {header ? <div className="shrink-0 overflow-hidden">{slot(header)}</div> : null}

      {onOpenSearch ? (
        <div className="mb-2 shrink-0 px-2">
          <button
            type="button"
            onClick={onOpenSearch}
            aria-label={searchLabel}
            aria-keyshortcuts={toKeyShortcuts(searchShortcut)}
            className={cn(
              "cursor-pointer rounded-none border border-neutral-800 bg-neutral-900 text-neutral-500 transition-colors duration-fast ease-apple hover:border-neutral-700 hover:text-neutral-400",
              c ? "mx-auto flex h-9 w-9 items-center justify-center" : "flex h-9 w-full items-center gap-2 px-3",
            )}
          >
            <SearchIcon className="h-4 w-4 shrink-0" aria-hidden="true" />
            {!c ? (
              <>
                <span className="text-sm">{searchLabel}</span>
                {searchShortcut ? <KeyHint keys={searchShortcut} /> : null}
              </>
            ) : null}
          </button>
        </div>
      ) : null}

      <nav
        {...navProps}
        className={cn("flex-1 space-y-4 overflow-y-auto overflow-x-hidden px-2", navProps?.className)}
      >
        {groups.map((group, gi) => (
          <div key={group.key ?? group.label ?? gi}>
            {/* Collapsed, a group's name cannot be shown — a rule keeps the
                grouping legible instead of running every item together. */}
            <div className="flex h-5 items-center overflow-hidden">
              {c || !group.label ? (
                <div className="mx-1 w-full border-t border-neutral-800" />
              ) : (
                <p className="whitespace-nowrap px-2.5 text-caption font-semibold uppercase tracking-wider text-neutral-500">
                  {group.label}
                </p>
              )}
            </div>
            <div className="space-y-0.5">
              {group.items.map((item, ii) => (
                <NavLink
                  key={item.key ?? `${item.href}-${ii}`}
                  item={item}
                  collapsed={c}
                  active={isActive(item, activePath) || isActive(item, pendingHref)}
                  LinkComponent={LinkComponent}
                  onNavigate={onNavigate}
                  onItemClick={onItemClick}
                />
              ))}
            </div>
          </div>
        ))}
      </nav>

      {footer ? (
        <div className="shrink-0 border-t border-neutral-800/60 px-2 pb-3 pt-2">{slot(footer)}</div>
      ) : null}
    </div>
  );
}

export default NavRail;
