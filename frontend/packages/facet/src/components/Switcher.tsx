"use client";

import * as React from "react";
import { cva, type VariantProps } from "class-variance-authority";

import { cn } from "../utils/cn";

const trackVariants = cva(
  // `relative` + `isolate`: the thumb is absolutely positioned inside and must
  // stack beneath the labels without escaping the track's stacking context.
  "relative isolate inline-flex items-center rounded-none border border-border bg-secondary p-0.5",
  {
    variants: {
      size: {
        default: "gap-0.5",
        sm: "gap-0.5",
      },
    },
    defaultVariants: { size: "default" },
  }
);

const segmentVariants = cva(
  // The segment never paints its own selected surface — the THUMB is the
  // surface, and there is exactly one of it. `border-transparent` keeps the
  // segment's box identical in both states so the thumb's measurement is stable.
  "relative z-10 inline-flex items-center justify-center whitespace-nowrap rounded-none border border-transparent font-medium transition-colors focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-ring disabled:pointer-events-none disabled:opacity-50",
  {
    variants: {
      size: {
        default: "h-8 px-3 text-sm",
        sm: "h-7 px-2.5 text-xs",
      },
      selected: {
        true: "text-foreground",
        false: "text-muted-foreground hover:text-foreground",
      },
    },
    defaultVariants: { size: "default", selected: false },
  }
);

export interface SwitcherOption {
  value: string;
  label: React.ReactNode;
}

export interface SwitcherProps
  extends Omit<React.HTMLAttributes<HTMLDivElement>, "onChange">,
    VariantProps<typeof trackVariants> {
  /** The selectable segments, left to right. */
  options: SwitcherOption[];
  /** Controlled value — must match one option's `value`. */
  value: string;
  /** Called with the newly selected value on click or keyboard move. */
  onChange: (value: string) => void;
  /** `default` (h-8) or `sm` (h-7). */
  size?: "default" | "sm";
  /** Disables the whole control; no segment is interactive or tabbable. */
  disabled?: boolean;
  /**
   * The selected surface. `neutral` (default) is the accent surface with a
   * hairline — selection as a control state. `solid` is the brand-orange
   * thumb with the dark label (owner pick "C4 · Solid", switcher round
   * 06-09-2026, for the Pulse dashboard's dimension cards). The alias
   * `SegmentedControl` keeps `neutral`, so no existing consumer changes.
   */
  tone?: "neutral" | "solid";
}

interface ThumbBox {
  left: number;
  top: number;
  width: number;
  height: number;
}

/**
 * Switcher — a single-select `radiogroup` of squared segments on a hairline
 * track, with ONE selected surface that glides between segments.
 *
 * Chosen by the owner in the 06-09-2026 switcher round for every Pulse
 * switcher (the seven dashboard dimension cards, the Search period and views,
 * Journeys, the Funnel modal): at rest it is exactly the segmented control the
 * estate already used; the upgrade is that the selected surface is one element
 * that travels (`duration-base` on `ease-apple`) instead of a fill that jumps
 * from segment to segment. The default surface is NEUTRAL (`bg-accent`) —
 * selection as a control state (settings redesign spec §2.3); `tone="solid"`
 * is the brand-orange thumb with the dark label, the owner's pick for the
 * Pulse dashboard's dimension cards ("C4 · Solid", 06-09-2026).
 *
 * The thumb is MEASURED from the selected segment (offset within the track),
 * so labels of any width glide correctly; a ResizeObserver re-measures on
 * reflow. The first placement is not animated — a thumb that slides in from
 * x=0 on mount reads as a glitch — and `prefers-reduced-motion` turns the glide
 * into a cut.
 *
 * Keyboard: selection follows focus. ArrowLeft/Up and ArrowRight/Down move
 * between segments (wrapping), Home/End jump to the ends, and a roving tabindex
 * keeps exactly one segment in the tab order. Name the group via `aria-label`.
 *
 * `SegmentedControl` is an alias of this component since 0.15.0.
 *
 * @example
 * <Switcher
 *   aria-label="Referrers view"
 *   size="sm"
 *   options={[
 *     { value: "referrers", label: "Referrers" },
 *     { value: "channels", label: "Channels" },
 *   ]}
 *   value={view}
 *   onChange={setView}
 * />
 */
const Switcher = React.forwardRef<HTMLDivElement, SwitcherProps>(
  ({ options, value, onChange, size = "default", disabled = false, tone = "neutral", className, ...props }, ref) => {
    const trackRef = React.useRef<HTMLDivElement | null>(null);
    const segmentRefs = React.useRef<Array<HTMLButtonElement | null>>([]);
    const [thumb, setThumb] = React.useState<ThumbBox | null>(null);
    // The first placement must not animate; after it, every move glides.
    const [settled, setSettled] = React.useState(false);

    const selectedIndex = options.findIndex((o) => o.value === value);
    // Keep the group reachable even if `value` matches nothing yet.
    const rovingIndex = selectedIndex === -1 ? 0 : selectedIndex;

    const setTrackRef = React.useCallback(
      (node: HTMLDivElement | null) => {
        trackRef.current = node;
        if (typeof ref === "function") ref(node);
        else if (ref) (ref as React.MutableRefObject<HTMLDivElement | null>).current = node;
      },
      [ref]
    );

    const measure = React.useCallback(() => {
      const el = selectedIndex === -1 ? null : segmentRefs.current[selectedIndex];
      if (!el) {
        setThumb(null);
        return;
      }
      // offsetLeft/Top are relative to the track (its `relative` makes it the
      // offsetParent), which is exactly the thumb's coordinate space.
      const next = { left: el.offsetLeft, top: el.offsetTop, width: el.offsetWidth, height: el.offsetHeight };
      setThumb((prev) =>
        prev && prev.left === next.left && prev.top === next.top && prev.width === next.width && prev.height === next.height
          ? prev
          : next
      );
    }, [selectedIndex]);

    // Measure before paint so the first frame already shows the thumb in place.
    React.useLayoutEffect(() => {
      measure();
    }, [measure, options, size]);

    // After the first placement has painted, allow the glide.
    React.useEffect(() => {
      if (settled || thumb === null) return;
      const id = requestAnimationFrame(() => setSettled(true));
      return () => cancelAnimationFrame(id);
    }, [settled, thumb]);

    // Labels can reflow (font load, container resize) — follow them.
    React.useEffect(() => {
      const el = trackRef.current;
      if (!el || typeof ResizeObserver === "undefined") return;
      const observer = new ResizeObserver(measure);
      observer.observe(el);
      return () => observer.disconnect();
    }, [measure]);

    const select = (index: number) => {
      const option = options[index];
      if (!option) return;
      onChange(option.value);
      // Selection follows focus — move focus to the newly selected segment.
      segmentRefs.current[index]?.focus();
    };

    const move = (delta: number) => {
      if (options.length === 0) return;
      const base = selectedIndex === -1 ? 0 : selectedIndex;
      const next = (base + delta + options.length) % options.length;
      select(next);
    };

    const handleKeyDown = (event: React.KeyboardEvent<HTMLButtonElement>) => {
      if (disabled) return;
      switch (event.key) {
        case "ArrowRight":
        case "ArrowDown":
          event.preventDefault();
          move(1);
          break;
        case "ArrowLeft":
        case "ArrowUp":
          event.preventDefault();
          move(-1);
          break;
        case "Home":
          event.preventDefault();
          select(0);
          break;
        case "End":
          event.preventDefault();
          select(options.length - 1);
          break;
        default:
          break;
      }
    };

    return (
      <div
        ref={setTrackRef}
        role="radiogroup"
        aria-disabled={disabled || undefined}
        className={cn(trackVariants({ size }), className)}
        {...props}
      >
        <span
          aria-hidden="true"
          data-facet-switcher-thumb=""
          data-settled={settled ? "" : undefined}
          data-tone={tone}
          className={cn(
            "pointer-events-none absolute left-0 top-0 z-0 rounded-none border",
            tone === "solid" ? "border-primary bg-primary" : "border-border bg-accent",
            // The glide: transform for position, width for label widths that differ.
            settled && "transition-[transform,width] duration-base ease-apple motion-reduce:transition-none"
          )}
          style={
            thumb
              ? {
                  transform: `translateX(${thumb.left}px) translateY(${thumb.top}px)`,
                  width: thumb.width,
                  height: thumb.height,
                }
              : { width: 0, height: 0, opacity: 0 }
          }
        />
        {options.map((option, index) => {
          const isSelected = index === selectedIndex;
          return (
            <button
              key={option.value}
              ref={(el) => {
                segmentRefs.current[index] = el;
              }}
              type="button"
              role="radio"
              aria-checked={isSelected}
              disabled={disabled}
              tabIndex={index === rovingIndex ? 0 : -1}
              onClick={() => {
                if (!disabled) onChange(option.value);
              }}
              onKeyDown={handleKeyDown}
              className={cn(
                segmentVariants({ size, selected: isSelected }),
                isSelected && tone === "solid" && "text-primary-foreground"
              )}
            >
              {option.label}
            </button>
          );
        })}
      </div>
    );
  }
);
Switcher.displayName = "Switcher";

export { Switcher };
