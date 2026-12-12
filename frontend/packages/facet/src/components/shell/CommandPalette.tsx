"use client";

import { useEffect, useRef, useState, type ReactNode } from "react";
import { Command } from "cmdk";
import { cn } from "../../utils/cn";
import { SearchIcon } from "../../icons";

export interface CommandAction {
  /**
   * Stable id, and the item's match value — which is why it must be unique
   * across ALL groups, not just within one.
   */
  id: string;
  label: string;
  onSelect: () => void;
  /** Icon slot — an icon component's element, a favicon, anything. */
  leading?: ReactNode;
  /** Key hint, space separated (`"g d"`). */
  shortcut?: string;
  /** Extra terms the filter should match but that are never rendered. */
  keywords?: string;
  /** Right-aligned secondary text — a domain, a type. */
  trailing?: ReactNode;
}

export interface CommandPaletteGroup {
  heading?: string;
  items: CommandAction[];
  key?: string;
}

export interface CommandPaletteProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  groups: CommandPaletteGroup[];
  /** Cycled every 3s while the field is empty. Pass one to hold it still. */
  placeholders?: string[];
  emptyLabel?: string;
  /** Accessible title for the dialog. */
  title?: string;
  description?: string;
  className?: string;
}

/**
 * Renders `text` with the characters of `query` picked out, matching cmdk's
 * subsequence filtering rather than a plain substring — so the highlight shows
 * WHY a result matched, which is the whole point of showing it.
 */
function HighlightMatch({ text, query }: { text: string; query: string }) {
  if (!query.trim()) return <>{text}</>;
  const lower = text.toLowerCase();
  const q = query.toLowerCase();
  let qi = 0;
  const parts: { char: string; match: boolean }[] = [];
  for (let i = 0; i < text.length; i++) {
    if (qi < q.length && lower.charAt(i) === q.charAt(qi)) {
      parts.push({ char: text.charAt(i), match: true });
      qi++;
    } else {
      parts.push({ char: text.charAt(i), match: false });
    }
  }
  return (
    <>
      {parts.map((p, i) =>
        p.match ? (
          <span key={i} className="text-brand-orange">
            {p.char}
          </span>
        ) : (
          p.char
        ),
      )}
    </>
  );
}

function Shortcut({ keys }: { keys: string }) {
  return (
    <span className="-me-1 ms-auto inline-flex items-center gap-0.5">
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

const DEFAULT_PLACEHOLDERS = ["Search...", "Go to a page...", "Find a command..."];

/**
 * The ⌘K command palette.
 *
 * Every entry is supplied by the consumer as a {@link CommandAction} with its
 * own `onSelect` — the palette navigates nothing itself and knows no routes,
 * so an app's permission gating stays in the app, where it can be enforced.
 */
export function CommandPalette({
  open,
  onOpenChange,
  groups,
  placeholders = DEFAULT_PLACEHOLDERS,
  emptyLabel = "No results found.",
  title = "Command Palette",
  description = "Search pages and actions",
  className,
}: CommandPaletteProps) {
  const [search, setSearch] = useState("");
  const [placeholderIdx, setPlaceholderIdx] = useState(0);
  const timer = useRef<ReturnType<typeof setInterval> | null>(null);

  useEffect(() => {
    if (open && !search && placeholders.length > 1) {
      setPlaceholderIdx(0);
      timer.current = setInterval(
        () => setPlaceholderIdx((i) => (i + 1) % placeholders.length),
        3000,
      );
    } else if (timer.current) {
      clearInterval(timer.current);
      timer.current = null;
    }
    return () => {
      if (timer.current) clearInterval(timer.current);
    };
  }, [open, search, placeholders.length]);

  // Keyed on the controlled prop, not only on this component's own close
  // handler: an app that closes the palette programmatically (on navigation,
  // say) would otherwise reopen it still holding the previous query.
  useEffect(() => {
    if (!open) setSearch("");
  }, [open]);

  const handleOpenChange = (next: boolean) => {
    onOpenChange(next);
  };

  const nonEmpty = groups.filter((g) => g.items.length > 0);

  return (
    <Command.Dialog
      open={open}
      onOpenChange={handleOpenChange}
      label={title}
      shouldFilter
      // 🔴 contentClassName, NOT className. cmdk's Dialog destructures
      // `contentClassName` onto the Radix Content — the element it tags
      // [cmdk-dialog] — and SPREADS THE REST, `className` included, onto the
      // inner Command root. So panel styling passed as `className` lands one
      // element too deep.
      //
      // That was survivable while nothing animated. It stopped being survivable
      // the moment facet.css began animating [cmdk-dialog]'s transform: a
      // transform on an ancestor becomes the CONTAINING BLOCK for its
      // position:fixed descendants, so the panel stopped resolving against the
      // viewport and flew in from the document's top-left, then SNAPPED back
      // when the animation ended and the transform disappeared. One bug, two
      // symptoms — "it comes from the corner" and "it lags".
      //
      // Putting the fixed/centred panel on [cmdk-dialog] means the animated
      // element IS the positioned element. Nothing is an ancestor of anything.
      contentClassName={cn(
        "fixed left-1/2 top-1/2 z-50 w-[calc(100%-2rem)] max-w-2xl -translate-x-1/2 -translate-y-1/2 overflow-hidden rounded-none border facet-glass text-popover-foreground",
        className,
      )}
      overlayClassName="fixed inset-0 z-50 bg-black/40"
    >
      <span className="sr-only">{description}</span>

      <div className="flex items-center border-b border-neutral-800 px-5" cmdk-input-wrapper="">
        <SearchIcon className="me-3 h-[18px] w-[18px] shrink-0 text-muted-foreground/80" aria-hidden="true" />
        <Command.Input
          value={search}
          onValueChange={setSearch}
          placeholder={placeholders[placeholderIdx] ?? placeholders[0]}
          className="flex h-12 w-full rounded-none bg-transparent py-3 text-sm caret-brand-orange outline-none placeholder:text-muted-foreground/70"
        />
      </div>

      <Command.List className="max-h-[480px] overflow-y-auto overflow-x-hidden">
        <Command.Empty className="py-6 text-center text-sm text-muted-foreground">
          {emptyLabel}
        </Command.Empty>

        {nonEmpty.map((group, gi) => (
          <Command.Group
            key={group.key ?? group.heading ?? gi}
            heading={group.heading}
            className="overflow-hidden p-2 text-foreground [&_[cmdk-group-heading]]:px-3 [&_[cmdk-group-heading]]:py-2 [&_[cmdk-group-heading]]:text-xs [&_[cmdk-group-heading]]:font-medium [&_[cmdk-group-heading]]:uppercase [&_[cmdk-group-heading]]:tracking-wider [&_[cmdk-group-heading]]:text-muted-foreground"
          >
            {group.items.map((item) => (
              <Command.Item
                key={item.id}
                // The ID is the match value, never the label: cmdk resolves the
                // highlighted item by string-comparing values, so two items
                // sharing a label (a site named "Settings" and the Settings
                // page) would both read as selected and Enter would always fire
                // the first. Label and keywords are scored separately.
                value={item.id}
                keywords={[item.label, item.keywords].filter(Boolean).join(" ").split(/\s+/)}
                onSelect={() => {
                  item.onSelect();
                  handleOpenChange(false);
                }}
                className="relative flex cursor-pointer select-none items-center gap-3 rounded-none px-2 py-1.5 text-sm outline-none transition-colors duration-fast ease-apple data-[disabled=true]:pointer-events-none data-[selected=true]:bg-white/[0.05] data-[selected=true]:text-white data-[disabled=true]:opacity-50 [&_svg]:pointer-events-none [&_svg]:shrink-0"
              >
                {item.leading ? <span className="shrink-0 opacity-60">{item.leading}</span> : null}
                <span className="truncate">
                  <HighlightMatch text={item.label} query={search} />
                </span>
                {item.trailing ? (
                  <span className="ms-auto truncate text-xs text-muted-foreground">{item.trailing}</span>
                ) : null}
                {item.shortcut ? <Shortcut keys={item.shortcut} /> : null}
              </Command.Item>
            ))}
          </Command.Group>
        ))}
      </Command.List>
    </Command.Dialog>
  );
}

export default CommandPalette;
