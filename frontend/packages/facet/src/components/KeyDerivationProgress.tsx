"use client";

import { cn } from "../utils/cn";

export interface KeyDerivationProgressProps {
  /** Caption, e.g. "Deriving vault key". */
  label?: string;
  /** Right-aligned hint, e.g. "~1.4s". */
  hint?: string;
  /** 0..1 for a determinate bar; omit for an indeterminate (sliding) bar. */
  progress?: number;
  className?: string;
}

/**
 * The narrow progress bar shown while multi-second key derivation runs
 * (PBKDF2 / OPAQUE). Protocol-agnostic: the page owns the crypto and the
 * optional `progress`; this component only renders the affordance + a live
 * region so the wait is legible instead of a context-free spinner.
 */
export function KeyDerivationProgress({
  label = "Deriving vault key",
  hint,
  progress,
  className,
}: KeyDerivationProgressProps) {
  const determinate = typeof progress === "number";
  const pct = determinate ? Math.max(0, Math.min(1, progress as number)) * 100 : undefined;

  return (
    <div className={cn("mt-2.5", className)} role="status" aria-live="polite">
      <div className="relative h-0.5 w-full overflow-hidden bg-input">
        <div
          className={cn(
            "h-full bg-brand-orange",
            determinate ? "transition-[width] duration-300" : "w-2/5 facet-progress-slide"
          )}
          style={determinate ? { width: `${pct}%` } : undefined}
        />
      </div>
      {/* The captions name a wait. They are words, so they are set in the text type: mono is for code. */}
      <div className="mt-2 flex justify-between gap-4 text-xs text-muted-foreground">
        <span>{label}</span>
        {hint && <span className="shrink-0 opacity-80">{hint}</span>}
      </div>
    </div>
  );
}
