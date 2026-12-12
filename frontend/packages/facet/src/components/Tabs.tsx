"use client";

import * as React from "react";

import { cn } from "../utils/cn";
import { ChevronLeftIcon, ChevronRightIcon } from "../icons";
import { Badge } from "./ui/badge";

export interface TabItem {
  /** Stable identifier, matched against `value` to determine the active tab. */
  id: string;
  /** Visible label. */
  label: React.ReactNode;
  /** Optional trailing count/status chip (rendered as a neutral Badge). */
  badge?: React.ReactNode;
  /** When true the tab is non-selectable and skipped by roving focus. */
  disabled?: boolean;
}

export interface TabsProps
  extends Omit<React.HTMLAttributes<HTMLDivElement>, "onChange"> {
  /** Ordered tab definitions. */
  items: TabItem[];
  /** `id` of the currently active tab (controlled). */
  value: string;
  /** Fired with the `id` of the tab the user selects. */
  onChange: (id: string) => void;
  /** Accessible name for the tablist. */
  "aria-label"?: string;
}

/**
 * Horizontal, keyboard-navigable tab bar.
 *
 * Renders a `role="tablist"` of `role="tab"` buttons with a roving tabindex:
 * only the active tab is in the page tab order, and `ArrowLeft`/`ArrowRight`
 * (plus `Home`/`End`) move selection between enabled tabs, wrapping at the ends.
 * The active tab is `text-brand-orange` with a 2px orange underline; inactive
 * tabs are muted with a foreground hover.
 *
 * When the tabs overflow their container the strip becomes horizontally
 * scrollable with edge-fade masks and caret nudge buttons that appear only on
 * the side that actually hides content — the proven mechanism ported from the
 * internal settings tab bar.
 *
 * Controlled: pass `value` + `onChange`. Provide an `aria-label` so the tablist
 * has an accessible name.
 */
export const Tabs = React.forwardRef<HTMLDivElement, TabsProps>(function Tabs(
  { items, value, onChange, className, "aria-label": ariaLabel, ...rest },
  ref
) {
  const scrollRef = React.useRef<HTMLDivElement>(null);
  const tabRefs = React.useRef<(HTMLButtonElement | null)[]>([]);
  const [canScrollLeft, setCanScrollLeft] = React.useState(false);
  const [canScrollRight, setCanScrollRight] = React.useState(false);

  const updateScrollState = React.useCallback(() => {
    const el = scrollRef.current;
    if (!el) return;
    setCanScrollLeft(el.scrollLeft > 2);
    setCanScrollRight(el.scrollLeft + el.clientWidth < el.scrollWidth - 2);
  }, []);

  React.useEffect(() => {
    updateScrollState();
    const el = scrollRef.current;
    if (!el) return;
    el.addEventListener("scroll", updateScrollState, { passive: true });
    // ResizeObserver is absent in SSR and some test environments — guard it so
    // the strip still renders; scroll-based updates keep the carets correct.
    let observer: ResizeObserver | undefined;
    if (typeof ResizeObserver !== "undefined") {
      observer = new ResizeObserver(updateScrollState);
      observer.observe(el);
    }
    return () => {
      el.removeEventListener("scroll", updateScrollState);
      observer?.disconnect();
    };
  }, [updateScrollState, items]);

  const nudge = (direction: -1 | 1) =>
    scrollRef.current?.scrollBy({ left: direction * 160, behavior: "smooth" });

  // Fade only the edges that actually hide content, so the last tab is never
  // masked when the bar is fully scrolled (or not scrollable at all).
  const maskImage =
    canScrollLeft && canScrollRight
      ? "linear-gradient(to right, transparent, #000 24px, #000 calc(100% - 24px), transparent)"
      : canScrollLeft
        ? "linear-gradient(to right, transparent, #000 24px)"
        : canScrollRight
          ? "linear-gradient(to right, #000 calc(100% - 24px), transparent)"
          : undefined;

  const selectedIndex = items.findIndex((it) => it.id === value);
  // The tab that carries tabindex 0 — the selected one, or the first enabled
  // tab when the selection is missing/disabled, so the strip is always reachable.
  const focusableIndex =
    selectedIndex >= 0 && !items[selectedIndex]?.disabled
      ? selectedIndex
      : items.findIndex((it) => !it.disabled);

  const moveFocus = (nextIndex: number) => {
    const next = items[nextIndex];
    if (!next || next.disabled) return;
    tabRefs.current[nextIndex]?.focus();
    onChange(next.id);
  };

  const handleKeyDown = (e: React.KeyboardEvent<HTMLDivElement>) => {
    const enabled = items
      .map((it, i) => ({ it, i }))
      .filter((x) => !x.it.disabled);
    if (enabled.length === 0) return;
    const pos = Math.max(
      0,
      enabled.findIndex((x) => x.i === focusableIndex)
    );
    let nextPos = pos;
    switch (e.key) {
      case "ArrowRight":
        nextPos = (pos + 1) % enabled.length;
        break;
      case "ArrowLeft":
        nextPos = (pos - 1 + enabled.length) % enabled.length;
        break;
      case "Home":
        nextPos = 0;
        break;
      case "End":
        nextPos = enabled.length - 1;
        break;
      default:
        return;
    }
    const target = enabled[nextPos];
    if (!target) return;
    e.preventDefault();
    moveFocus(target.i);
  };

  const caretClass =
    "absolute top-1/2 z-10 flex size-7 -translate-y-1/2 items-center justify-center rounded-none border border-border bg-card text-muted-foreground transition-colors hover:text-foreground";

  return (
    <div ref={ref} className={cn("relative", className)} {...rest}>
      {canScrollLeft && (
        <button
          type="button"
          tabIndex={-1}
          onClick={() => nudge(-1)}
          aria-label="Scroll tabs left"
          className={cn(caretClass, "left-0")}
        >
          <ChevronLeftIcon className="size-3.5" weight="bold" />
        </button>
      )}
      <div
        ref={scrollRef}
        role="tablist"
        aria-label={ariaLabel}
        aria-orientation="horizontal"
        onKeyDown={handleKeyDown}
        className="flex gap-1 overflow-x-auto overflow-y-hidden pb-px [scrollbar-width:none] [&::-webkit-scrollbar]:hidden"
        style={maskImage ? { maskImage, WebkitMaskImage: maskImage } : undefined}
      >
        {items.map((tab, i) => {
          const isActive = tab.id === value;
          return (
            <button
              key={tab.id}
              ref={(node) => {
                tabRefs.current[i] = node;
              }}
              type="button"
              role="tab"
              aria-selected={isActive}
              disabled={tab.disabled}
              tabIndex={i === focusableIndex ? 0 : -1}
              onClick={() => {
                if (!tab.disabled) onChange(tab.id);
              }}
              className={cn(
                "relative inline-flex items-center gap-2 whitespace-nowrap rounded-none px-3 py-2 text-sm font-medium transition-colors focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-ring disabled:cursor-not-allowed disabled:opacity-50",
                isActive
                  ? "text-brand-orange"
                  : "text-muted-foreground hover:text-foreground"
              )}
            >
              {tab.label}
              {tab.badge != null && (
                <Badge variant="neutral" size="sm">
                  {tab.badge}
                </Badge>
              )}
              {isActive && (
                <span
                  aria-hidden
                  className="absolute bottom-0 left-2 right-2 h-0.5 bg-brand-orange"
                />
              )}
            </button>
          );
        })}
      </div>
      {canScrollRight && (
        <button
          type="button"
          tabIndex={-1}
          onClick={() => nudge(1)}
          aria-label="Scroll tabs right"
          className={cn(caretClass, "right-0")}
        >
          <ChevronRightIcon className="size-3.5" weight="bold" />
        </button>
      )}
    </div>
  );
});

Tabs.displayName = "Tabs";
