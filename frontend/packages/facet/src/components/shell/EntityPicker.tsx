"use client";

import { useCallback, useEffect, useRef, useState, type ReactNode } from "react";
import { createPortal } from "react-dom";
import { AnimatePresence, motion } from "framer-motion";
import { cn } from "../../utils/cn";
import { DURATION_FAST, EASE_APPLE } from "../../motion";
import { ChevronDownIcon } from "../../icons";

export interface EntityPickerItem {
  id: string;
  label: string;
  /** Second line — a domain, a slug, an id. */
  sublabel?: string;
  /** Icon slot: a favicon, an avatar, a status dot. */
  leading?: ReactNode;
  /** Extra text matched by the filter but never rendered. */
  keywords?: string;
}

export interface EntityPickerProps {
  items: EntityPickerItem[];
  activeId?: string | null;
  onSelect: (id: string) => void;
  /** Trigger content. Defaults to the active item's label. */
  trigger?: ReactNode;
  /** Hides the search field when false. Default: shown above 7 items. */
  searchable?: boolean;
  searchPlaceholder?: string;
  emptyLabel?: string;
  /** Pinned under the list — conventionally a "create new" link. */
  footer?: ReactNode;
  /** Accessible name for the trigger. */
  label?: string;
  className?: string;
  triggerProps?: React.ButtonHTMLAttributes<HTMLButtonElement>;
}

/**
 * A searchable dropdown for switching the active entity — the site, project or
 * workspace a page is scoped to.
 *
 * Designed to sit INSIDE a {@link Breadcrumb} as one crumb, which is why the
 * trigger is bare text rather than a bordered control: the trail reads as one
 * line, and the entity is the part of it you can change.
 */
export function EntityPicker({
  items,
  activeId = null,
  onSelect,
  trigger,
  searchable,
  searchPlaceholder = "Search...",
  emptyLabel = "No matches",
  footer,
  label = "Switch",
  className,
  triggerProps,
}: EntityPickerProps) {
  const [open, setOpen] = useState(false);
  const [search, setSearch] = useState("");
  const rootRef = useRef<HTMLDivElement>(null);
  const panelRef = useRef<HTMLDivElement>(null);
  const buttonRef = useRef<HTMLButtonElement>(null);
  const [pos, setPos] = useState<{ left: number; top: number } | null>(null);

  const showSearch = searchable ?? items.length > 7;
  const active = items.find((i) => i.id === activeId);

  const updatePosition = useCallback(() => {
    if (!buttonRef.current) return;
    const rect = buttonRef.current.getBoundingClientRect();
    let top = rect.bottom + 4;
    if (panelRef.current) {
      const maxTop = window.innerHeight - panelRef.current.offsetHeight - 8;
      top = Math.min(top, Math.max(8, maxTop));
    }
    setPos({ left: rect.left, top });
  }, []);

  const close = useCallback(() => {
    setOpen(false);
    setSearch("");
  }, []);

  /**
   * Close and hand focus back to the trigger. Used when the user finished with
   * the panel deliberately — selecting, Escape, the footer. NOT used for an
   * outside click, which would yank focus away from whatever they just clicked.
   */
  const closeAndRestore = useCallback(() => {
    close();
    buttonRef.current?.focus();
  }, [close]);

  useEffect(() => {
    const handler = (e: MouseEvent) => {
      const target = e.target as Node;
      if (
        rootRef.current && !rootRef.current.contains(target) &&
        (!panelRef.current || !panelRef.current.contains(target))
      ) {
        if (open) close();
      }
    };
    document.addEventListener("mousedown", handler);
    return () => document.removeEventListener("mousedown", handler);
  }, [open, close]);

  // Escape must work whether or not the search field is rendered. Scoped to the
  // input, dismissal silently became mouse-only below the `searchable`
  // threshold — the same control losing a key depending on how much data it had.
  useEffect(() => {
    if (!open) return;
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.key === "Escape") {
        e.stopPropagation();
        closeAndRestore();
      }
    };
    document.addEventListener("keydown", onKeyDown);
    return () => document.removeEventListener("keydown", onKeyDown);
  }, [open, closeAndRestore]);

  // With no search field there is nothing autofocused, so the next Tab would
  // walk into the page behind the panel instead of into its options.
  useEffect(() => {
    if (open && !showSearch) panelRef.current?.focus();
  }, [open, showSearch]);

  useEffect(() => {
    if (!open) return;
    updatePosition();
    requestAnimationFrame(() => updatePosition());
  }, [open, updatePosition]);

  const q = search.trim().toLowerCase();
  const filtered = q
    ? items.filter((i) =>
        [i.label, i.sublabel, i.keywords]
          .filter(Boolean)
          .some((s) => s!.toLowerCase().includes(q)),
      )
    : items;

  const dropdown = (
    <AnimatePresence>
      {open ? (
        <motion.div
          ref={panelRef}
          initial={{ opacity: 0, y: 10, scale: 0.95 }}
          animate={{ opacity: 1, y: 0, scale: 1 }}
          exit={{ opacity: 0, y: 10, scale: 0.95 }}
          transition={{ duration: DURATION_FAST, ease: EASE_APPLE }}
          role="listbox"
          tabIndex={-1}
          className="facet-glass fixed z-50 w-[240px] origin-top-left overflow-hidden rounded-none border outline-none"
          style={pos ? { left: pos.left, top: pos.top } : undefined}
        >
          {showSearch ? (
            <div className="p-2">
              <input
                type="text"
                autoFocus
                placeholder={searchPlaceholder}
                value={search}
                onChange={(e) => setSearch(e.target.value)}
                className="w-full rounded-none border border-neutral-800 bg-white/[0.04] px-3 py-1.5 text-sm text-foreground outline-none placeholder:text-neutral-400 focus:ring-2 focus:ring-brand-orange/40"
              />
            </div>
          ) : null}

          <div className="max-h-64 overflow-y-auto">
            {filtered.map((item) => {
              const isActive = item.id === activeId;
              return (
                <button
                  type="button"
                  key={item.id}
                  role="option"
                  aria-selected={isActive}
                  onClick={() => {
                    onSelect(item.id);
                    closeAndRestore();
                  }}
                  className={cn(
                    "flex w-full items-center gap-2.5 px-4 py-2 text-left text-sm transition-colors duration-fast ease-apple",
                    isActive
                      ? "bg-brand-orange/10 font-medium text-brand-orange"
                      : "text-neutral-300 hover:bg-white/[0.06]",
                  )}
                >
                  {item.leading ? <span className="shrink-0">{item.leading}</span> : null}
                  <span className="flex min-w-0 flex-col">
                    <span className="truncate">{item.label}</span>
                    {item.sublabel ? (
                      <span className="truncate text-xs text-neutral-400">{item.sublabel}</span>
                    ) : null}
                  </span>
                </button>
              );
            })}
            {filtered.length === 0 ? (
              <p className="py-4 text-center text-sm text-neutral-500">{emptyLabel}</p>
            ) : null}
          </div>

          {footer ? (
            <div className="border-t border-neutral-800/60 p-2" onClick={closeAndRestore}>
              {footer}
            </div>
          ) : null}
        </motion.div>
      ) : null}
    </AnimatePresence>
  );

  return (
    <div className={cn("relative", className)} ref={rootRef}>
      <button
        type="button"
        ref={buttonRef}
        onClick={() => (open ? close() : setOpen(true))}
        aria-haspopup="listbox"
        aria-expanded={open}
        // Only when there is no visible label to read. Overriding it
        // unconditionally announced "Switch" while the crumb visibly read the
        // active entity's name, so voice control could not target what it saw.
        aria-label={active || trigger ? undefined : label}
        {...triggerProps}
        className={cn(
          "inline-flex max-w-[180px] cursor-pointer items-center gap-2 text-neutral-500 transition-colors duration-fast ease-apple hover:text-neutral-300",
          triggerProps?.className,
        )}
      >
        {trigger ?? (
          <>
            {active?.leading ? <span className="shrink-0">{active.leading}</span> : null}
            <span className="truncate">{active?.label ?? label}</span>
          </>
        )}
        <ChevronDownIcon className="h-3 w-3 shrink-0 translate-y-px" aria-hidden="true" />
      </button>
      {typeof document !== "undefined" ? createPortal(dropdown, document.body) : dropdown}
    </div>
  );
}

export default EntityPicker;
