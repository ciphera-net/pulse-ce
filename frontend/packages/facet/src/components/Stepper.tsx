"use client";

import { cn } from "../utils/cn";

export interface StepperStep {
  label: string;
}

export interface StepperProps {
  steps: StepperStep[];
  current: number;
  className?: string;
}

/** Labeled, bordered step rail (mockup `.steps`). */
export function Stepper({ steps, current, className }: StepperProps) {
  return (
    <div className={cn("flex border border-input", className)} role="list">
      {steps.map((s, i) => {
        const state = i < current ? "done" : i === current ? "active" : "upcoming";
        return (
          <div
            key={i}
            role="listitem"
            aria-current={state === "active" ? "step" : undefined}
            className={cn(
              "flex flex-1 items-center gap-1.5 border-r border-input px-2.5 py-2 text-[11px] last:border-r-0",
              state === "active" && "bg-card text-white",
              state === "done" && "text-muted-foreground",
              state === "upcoming" && "text-muted-foreground/60"
            )}
          >
            <span className={cn("font-mono text-[10px]", state === "active" && "text-brand-orange")}>
              {String(i + 1).padStart(2, "0")}
            </span>
            {s.label}
          </div>
        );
      })}
    </div>
  );
}

export interface StepIndicatorProps {
  total: number;
  current: number;
  className?: string;
  /** Accessible name for the progressbar (ARIA requires one). */
  label?: string;
}

/** Compact dot/pill progress (sharpened from the signup StepIndicator). */
export function StepIndicator({ total, current, className, label = "Step progress" }: StepIndicatorProps) {
  return (
    <div
      className={cn("flex items-center gap-1.5", className)}
      role="progressbar"
      aria-label={label}
      aria-valuemin={1}
      aria-valuemax={total}
      aria-valuenow={current + 1}
    >
      {Array.from({ length: total }).map((_, i) => (
        <div
          key={i}
          className={cn(
            "h-1.5 transition-all",
            i === current
              ? "w-6 bg-brand-orange"
              : i < current
                ? "w-1.5 bg-brand-orange/60"
                : "w-1.5 bg-neutral-700"
          )}
        />
      ))}
    </div>
  );
}
