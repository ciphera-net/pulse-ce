/**
 * Shared motion constants — one easing curve, one duration scale, one spring,
 * across every framer-motion consumer in Facet.
 */

/** iOS-standard easing — arrives rather than approaches. */
export const EASE_APPLE = [0.32, 0.72, 0, 1] as const;

/**
 * CSS's own `ease`, spelled out for framer-motion.
 *
 * ⚠️ Used ONLY by the mobile drawer, and only to match Pulse. Pulse animates
 * that drawer with tailwindcss-animate's `animate-in`, which carries no `ease-*`
 * class, so it falls through to the browser default — i.e. Pulse's curve is an
 * accident rather than a choice. Warden used EASE_APPLE and looked SLIGHTLY
 * different at the same 250ms.
 *
 * Owner directed exact parity over the nicer curve (27-08-2026). Reverting is
 * one word: swap this back to EASE_APPLE in AppShell. Do NOT spread this to
 * anything else — EASE_APPLE remains the house curve everywhere.
 */
export const EASE_CSS_DEFAULT = [0.25, 0.1, 0.25, 1] as const;

/** Duration scale in seconds (framer-motion expects seconds). */
export const DURATION_FAST = 0.15;
export const DURATION_BASE = 0.25;
export const DURATION_SLOW = 0.4;
export const DURATION_GENTLE = 0.6;

/** Underdamped spring (~3% overshoot). */
export const SPRING = { type: "spring" as const, stiffness: 400, damping: 35 };

/** Default tween for opacity/color/layout. */
export const TIMING = { duration: DURATION_BASE, ease: EASE_APPLE } as const;
