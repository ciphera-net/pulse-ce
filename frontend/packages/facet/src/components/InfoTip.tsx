"use client";

import * as React from "react";
import * as PopoverPrimitive from "@radix-ui/react-popover";
import { Info } from "@phosphor-icons/react";

import { cn } from "../utils/cn";

/**
 * InfoTip — the metric info layer's one affordance: a quiet ⓘ glyph whose
 * panel says what a number actually counts.
 *
 * It is a POPOVER, not a tooltip: the panel can hold a link ("Learn more →"),
 * so it needs focus management, Escape, outside-click dismissal and a hover
 * bridge — all Radix Popover.
 *
 * ONE anatomy, always: title, definition, the worked example when there is
 * one, and the Learn-more footer when the term is published. Opening by hover
 * and opening by click render exactly the same panel. An earlier version grew
 * the title and example only once pinned; a panel that changes shape when you
 * click it reads as a bug, so the two states now differ only in whether focus
 * moves into the panel and whether it survives the pointer leaving.
 *
 * Placement grammar (the caller's duty, enforced by review, stated here so
 * the component's docs carry the rule): a resident InfoTip belongs where a
 * metric's NAME labels a whole surface — a chart toolbar's active-metric
 * label, a card's unit label, a panel header, a provenance term — and never
 * on repeated value rows; rows carry the sentence via `aria-describedby`
 * instead. Coverage is all-or-none across a sibling set.
 *
 * `definition` is the registry gate: without one the component renders
 * nothing at all — a glyph must never promise a sentence that does not
 * exist. Example content must be server-supplied values, never client
 * arithmetic; when a value is unmeasured, omit the example rather than
 * fabricate it.
 *
 * Only one InfoTip is open at a time, module-wide.
 */

export const infoTipPanelClassName =
  "facet-glass-dark z-50 max-w-xs select-text rounded-none border px-3 py-2.5 text-xs font-normal leading-relaxed text-neutral-300";

/**
 * The glyph's own classes.
 *
 * Resting colour is a NEUTRAL, and brand orange appears only under `hover:`
 * and `focus-visible:`. That split is the rule, not a detail: in this estate
 * orange marks the thing you are on — the selected metric, the active tab —
 * so permanent furniture in the accent would spend that meaning on an element
 * nobody chose. The affordance earns its visibility from WEIGHT instead
 * (bold, 14px, neutral-400), which is what the eye catches at this size.
 */
export const infoTipGlyphClassName =
  "inline-flex h-6 w-6 shrink-0 cursor-help items-center justify-center rounded-none text-neutral-400 transition-colors ease-apple hover:text-brand-orange focus-visible:text-brand-orange focus-visible:outline focus-visible:outline-1 focus-visible:outline-offset-2 focus-visible:outline-brand-orange";

export interface InfoTipProps {
  /** The canonical sentence. Null/empty renders NOTHING — the registry gate. */
  definition: React.ReactNode;
  /** Term title — always shown when given. */
  title?: string;
  /**
   * Worked-example line. Server-supplied values only; omit (don't fabricate)
   * when a value is unmeasured.
   */
  example?: React.ReactNode;
  /** Glossary anchor. The Learn-more footer renders only when present. */
  learnMoreHref?: string;
  side?: "top" | "right" | "bottom" | "left";
  align?: "start" | "center" | "end";
  sideOffset?: number;
  /** Hover-open delay in ms; matches the Tooltip default. */
  openDelay?: number;
  /** Icon size in px (default 14). The hit target stays 24px regardless. */
  glyphSize?: number;
  className?: string;
  glyphClassName?: string;
  "aria-label"?: string;
}

// One open InfoTip module-wide: opening any closes the previous.
let closeActiveInfoTip: (() => void) | null = null;

export function InfoTip({
  definition,
  title,
  example,
  learnMoreHref,
  side = "bottom",
  align = "start",
  sideOffset = 7,
  openDelay = 200,
  glyphSize = 14,
  className,
  glyphClassName,
  "aria-label": ariaLabel,
}: InfoTipProps) {
  const [open, setOpen] = React.useState(false);
  const [pinned, setPinned] = React.useState(false);
  // Written SYNCHRONOUSLY by show()/close(), not during render: Radix fires
  // onOpenAutoFocus before React re-renders, so a ref synced in render still
  // reads the pre-click value and the pinned panel never takes focus.
  const pinnedRef = React.useRef(false);
  const glyphRef = React.useRef<HTMLButtonElement>(null);
  // Whether the reader's focus ever entered the panel. Decides whether
  // closing should hand focus back to the glyph: a keyboard user who pressed
  // Escape must land somewhere sensible, while a hover-away close must not
  // steal focus from wherever they actually are.
  const focusEnteredPanel = React.useRef(false);
  // What the panel was when the press STARTED. The toggle reads this rather
  // than live state, because anything that closes the panel between
  // pointerdown and click — an outside-press handler that did not recognise
  // our own glyph, a blur, a competing overlay — would otherwise make the
  // click re-open what the reader meant to dismiss. Measured on a real page:
  // the panel needed two clicks to close and stayed pinned in between.
  const pinnedAtPress = React.useRef(false);
  const contentRef = React.useRef<HTMLDivElement>(null);
  const openTimer = React.useRef<ReturnType<typeof setTimeout> | null>(null);
  const closeTimer = React.useRef<ReturnType<typeof setTimeout> | null>(null);

  const clearTimers = React.useCallback(() => {
    if (openTimer.current) clearTimeout(openTimer.current);
    if (closeTimer.current) clearTimeout(closeTimer.current);
    openTimer.current = null;
    closeTimer.current = null;
  }, []);

  const close = React.useCallback(() => {
    clearTimers();
    pinnedRef.current = false;
    if (focusEnteredPanel.current) {
      focusEnteredPanel.current = false;
      glyphRef.current?.focus();
    }
    setOpen(false);
    setPinned(false);
    if (closeActiveInfoTip === close) closeActiveInfoTip = null;
  }, [clearTimers]);

  const show = React.useCallback(
    (pin: boolean) => {
      clearTimers();
      if (closeActiveInfoTip && closeActiveInfoTip !== close) closeActiveInfoTip();
      closeActiveInfoTip = close;
      setOpen(true);
      if (pin) {
        pinnedRef.current = true;
        setPinned(true);
      }
    },
    [clearTimers, close],
  );

  React.useEffect(() => {
    return () => {
      clearTimers();
      if (closeActiveInfoTip === close) closeActiveInfoTip = null;
    };
  }, [clearTimers, close]);

  // The registry gate: no sentence, no glyph.
  if (definition == null || definition === "") return null;

  const scheduleOpen = () => {
    if (openTimer.current || open) return;
    openTimer.current = setTimeout(() => {
      openTimer.current = null;
      show(false);
    }, openDelay);
  };
  const scheduleClose = () => {
    if (pinnedRef.current) return;
    if (openTimer.current) {
      clearTimeout(openTimer.current);
      openTimer.current = null;
    }
    if (closeTimer.current) clearTimeout(closeTimer.current);
    closeTimer.current = setTimeout(() => {
      closeTimer.current = null;
      close();
    }, 150);
  };
  const cancelClose = () => {
    if (closeTimer.current) {
      clearTimeout(closeTimer.current);
      closeTimer.current = null;
    }
  };

  return (
    <PopoverPrimitive.Root open={open} onOpenChange={(next) => (next ? show(true) : close())}>
      <PopoverPrimitive.Anchor asChild>
        <button
          ref={glyphRef}
          type="button"
          aria-label={ariaLabel ?? (title ? `About ${title}` : "What this counts")}
          aria-expanded={open}
          aria-haspopup="dialog"
          className={cn(infoTipGlyphClassName, open && "text-neutral-200", glyphClassName)}
          onPointerEnter={scheduleOpen}
          onPointerLeave={scheduleClose}
          onFocus={scheduleOpen}
          onBlur={(event) => {
            // Tabbing from the glyph INTO the panel must not dismiss it, or
            // the Learn-more link is unreachable by keyboard unless the
            // reader first pins. Measured in a real browser: without this,
            // the panel closed mid-Tab and focus skipped past the link.
            const next = event.relatedTarget as Node | null;
            if (next && contentRef.current?.contains(next)) return;
            scheduleClose();
          }}
          onPointerDown={() => {
            pinnedAtPress.current = pinnedRef.current;
          }}
          onKeyDown={(event) => {
            if (event.key === "Enter" || event.key === " ") pinnedAtPress.current = pinnedRef.current;
          }}
          onClick={() => {
            if (pinnedAtPress.current) close();
            else show(true);
            pinnedAtPress.current = false;
          }}
        >
          <Info size={glyphSize} weight="bold" aria-hidden />
        </button>
      </PopoverPrimitive.Anchor>
      <PopoverPrimitive.Portal>
        <PopoverPrimitive.Content
          ref={contentRef}
          side={side}
          align={align}
          sideOffset={sideOffset}
          collisionPadding={8}
          className={cn(infoTipPanelClassName, className)}
          onPointerEnter={cancelClose}
          onPointerLeave={scheduleClose}
          onFocusCapture={() => {
            focusEnteredPanel.current = true;
          }}
          // Hover must never steal focus; a pin moves focus into the panel
          // so the footer link is keyboard-reachable.
          onOpenAutoFocus={(event) => {
            if (!pinnedRef.current) event.preventDefault();
          }}
          onEscapeKeyDown={close}
          onCloseAutoFocus={(event) => {
            // There is no Radix Trigger here (the glyph is an Anchor), so the
            // default restore lands on <body>. close() has already returned
            // focus to the glyph when it belonged there.
            event.preventDefault();
          }}
          // The glyph is an Anchor, not a Trigger, so a press on it reaches
          // this handler as an "outside" press. Closing here would fight the
          // button's own toggle — measured in a real browser: the panel
          // closed and the click reopened it, so it could never be dismissed
          // by clicking the glyph again. Let the button own that gesture.
          onPointerDownOutside={(event) => {
            const original = (event.detail as { originalEvent?: Event } | undefined)?.originalEvent;
            const path = (original as unknown as { composedPath?: () => EventTarget[] })?.composedPath?.() ?? [];
            const glyph = glyphRef.current;
            const pressedGlyph =
              !!glyph &&
              (path.includes(glyph) ||
                (original?.target instanceof Node && glyph.contains(original.target)) ||
                (event.target instanceof Node && glyph.contains(event.target)));
            if (pressedGlyph) {
              event.preventDefault();
              return;
            }
            close();
          }}
          onBlurCapture={(event) => {
            const next = event.relatedTarget as Node | null;
            if (next && (contentRef.current?.contains(next) || glyphRef.current?.contains(next))) return;
            if (!pinnedRef.current) scheduleClose();
          }}
          onFocusOutside={(event) => {
            if (!pinnedRef.current) event.preventDefault();
          }}
        >
          {title ? (
            <div className="mb-1 text-xs font-semibold text-neutral-50">{title}</div>
          ) : null}
          <div>{definition}</div>
          {example ? (
            <div className="mt-2 border border-neutral-800 bg-neutral-800/40 px-2.5 py-2 text-[11px] leading-relaxed text-neutral-400 tabular-nums">
              {example}
            </div>
          ) : null}
          {learnMoreHref ? (
            <a
              href={learnMoreHref}
              target="_blank"
              rel="noreferrer"
              className="mt-2 flex items-center gap-1 border-t border-neutral-800 pt-2 text-[11px] text-neutral-400 transition-colors ease-apple hover:text-neutral-50 focus-visible:outline focus-visible:outline-1 focus-visible:outline-offset-2 focus-visible:outline-neutral-300"
            >
              Learn more →
            </a>
          ) : null}
        </PopoverPrimitive.Content>
      </PopoverPrimitive.Portal>
    </PopoverPrimitive.Root>
  );
}

InfoTip.displayName = "InfoTip";
