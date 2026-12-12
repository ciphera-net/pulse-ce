import { useCallback, useEffect, useRef, useState, type ReactNode } from "react";
import { DURATION_FAST, EASE_APPLE } from "@ciphera-net/facet";

/**
 * A button that confirms only when it is pressed and held. A fill sweeps
 * across it over `durationMs`; letting go, or the pointer drifting more than
 * 8 px off the button, rolls the fill back and nothing happens.
 *
 * Built after dqnamo.com/experiments/hold-to-confirm, with these differences,
 * each deliberate:
 * - A KEYBOARD hold (Enter or Space held down) animates too. The reference
 *   jumps its fill to full on keydown while the action still needs ~1 s more,
 *   so the button looks done when it is not.
 * - One synthetic click (`detail === 0` with no hold in progress: a screen
 *   reader's or voice control's activation) confirms at once. Those users
 *   cannot hold; the Undo window that follows every confirm is their safety
 *   net. A real Enter or Space never produces that click: the hold cancels
 *   the key's default activation.
 * - Reduced motion: the fill fades in place instead of sweeping. The hold is
 *   just as long.
 * - Colour is Facet's `destructive` token: a tint at rest, the solid fill
 *   under the pointer, the label inverted to `destructive-foreground` under it.
 */
export interface HoldToConfirmProps {
  /** The visible label, icon included, e.g. `<><TrashIcon /> Hold to delete</>`. Say "Hold to …": it is the accessible name. */
  children: ReactNode;
  onConfirm: () => void;
  /** How long to hold, in ms. Default 1600. */
  durationMs?: number;
  disabled?: boolean;
  className?: string;
  /** Overrides the accessible name when the label is not enough. */
  "aria-label"?: string;
  id?: string;
}

// Letting go rolls the fill back on the house curve; the hold itself is
// linear, so the fill's width is an honest measure of the time held.
const CANCEL_MS = Math.round(DURATION_FAST * 1000);
const HOUSE_EASE = `cubic-bezier(${EASE_APPLE.join(", ")})`;
const DRIFT_PX = 8;

function usePrefersReducedMotion(): boolean {
  const [reduced, setReduced] = useState(false);
  useEffect(() => {
    if (typeof window === "undefined" || !window.matchMedia) return;
    const mq = window.matchMedia("(prefers-reduced-motion: reduce)");
    setReduced(mq.matches);
    const on = (e: MediaQueryListEvent) => setReduced(e.matches);
    mq.addEventListener?.("change", on);
    return () => mq.removeEventListener?.("change", on);
  }, []);
  return reduced;
}

export function HoldToConfirm({
  children,
  onConfirm,
  durationMs = 1600,
  disabled = false,
  className,
  "aria-label": ariaLabel,
  id,
}: HoldToConfirmProps) {
  const [holding, setHolding] = useState(false);
  const timer = useRef<ReturnType<typeof setTimeout> | null>(null);
  const active = useRef<"pointer" | "key" | null>(null);
  const reduced = usePrefersReducedMotion();
  // The latest onConfirm, read when the hold completes: a parent re-render
  // mid-hold must neither restart the hold nor fire a stale callback.
  const confirmRef = useRef(onConfirm);
  confirmRef.current = onConfirm;

  const clear = () => {
    if (timer.current) {
      clearTimeout(timer.current);
      timer.current = null;
    }
  };
  const cancel = useCallback(() => {
    clear();
    active.current = null;
    setHolding(false);
  }, []);
  const finish = useCallback(() => {
    clear();
    active.current = null;
    setHolding(false);
    confirmRef.current();
  }, []);
  const start = useCallback(
    (by: "pointer" | "key") => {
      if (disabled || active.current) return;
      active.current = by;
      setHolding(true);
      timer.current = setTimeout(finish, durationMs);
    },
    [disabled, durationMs, finish],
  );

  // Disabled mid-hold (a field emptied, a request started): the hold is void.
  useEffect(() => {
    if (disabled && active.current) cancel();
  }, [disabled, cancel]);
  useEffect(() => clear, []);

  const sweep = holding ? "inset(0 0 0 0)" : "inset(0 100% 0 0)";
  const fillStyle = reduced
    ? {
        clipPath: "inset(0 0 0 0)",
        opacity: holding ? 1 : 0,
        transition: holding ? `opacity ${durationMs}ms linear` : `opacity ${CANCEL_MS}ms ${HOUSE_EASE}`,
      }
    : {
        clipPath: sweep,
        transition: holding ? `clip-path ${durationMs}ms linear` : `clip-path ${CANCEL_MS}ms ${HOUSE_EASE}`,
      };

  return (
    <button
      id={id}
      type="button"
      disabled={disabled}
      aria-label={ariaLabel}
      data-hold-confirm=""
      data-holding={holding ? "" : undefined}
      // iOS shows its long-press callout on a held link or image; a button can
      // still raise the text-selection loupe. Neither may interrupt a hold.
      style={{ WebkitTouchCallout: "none" }}
      className={[
        "relative isolate inline-flex h-9 touch-none select-none items-center justify-center overflow-hidden rounded-none border px-3 text-sm font-medium outline-none",
        "border-destructive/60 bg-destructive/10 text-destructive",
        "transition-transform duration-150 motion-reduce:transition-none data-[holding]:scale-[0.98] motion-reduce:data-[holding]:scale-100",
        "focus-visible:ring-2 focus-visible:ring-destructive focus-visible:ring-offset-2 focus-visible:ring-offset-background",
        "disabled:cursor-not-allowed disabled:opacity-50",
        className ?? "",
      ].join(" ")}
      onPointerDown={(e) => {
        if (e.button !== 0) return;
        e.currentTarget.setPointerCapture?.(e.pointerId);
        start("pointer");
      }}
      onPointerUp={() => {
        if (active.current === "pointer") cancel();
      }}
      onPointerCancel={cancel}
      onLostPointerCapture={() => {
        if (active.current === "pointer") cancel();
      }}
      onPointerMove={(e) => {
        if (active.current !== "pointer") return;
        const r = e.currentTarget.getBoundingClientRect();
        const out =
          e.clientX < r.left - DRIFT_PX ||
          e.clientX > r.right + DRIFT_PX ||
          e.clientY < r.top - DRIFT_PX ||
          e.clientY > r.bottom + DRIFT_PX;
        if (out) cancel();
      }}
      onKeyDown={(e) => {
        if (e.key !== "Enter" && e.key !== " ") return;
        // Enter activates a button on keydown and Space on keyup: the hold
        // owns both keys, so neither may click.
        e.preventDefault();
        if (!e.repeat) start("key");
      }}
      onKeyUp={(e) => {
        if (e.key !== "Enter" && e.key !== " ") return;
        e.preventDefault();
        if (active.current === "key") cancel();
      }}
      onBlur={() => {
        if (active.current === "key") cancel();
      }}
      onClick={(e) => {
        // Assistive technology activates with one synthetic click and cannot hold.
        if (e.detail === 0 && !active.current && !disabled) confirmRef.current();
      }}
      onContextMenu={(e) => {
        if (active.current) e.preventDefault();
      }}
    >
      <span className="relative flex items-center justify-center gap-1.5">{children}</span>
      <span
        aria-hidden="true"
        data-hold-fill=""
        className="absolute inset-0 flex items-center justify-center gap-1.5 bg-destructive px-3 text-destructive-foreground"
        style={fillStyle}
      >
        {children}
      </span>
    </button>
  );
}
