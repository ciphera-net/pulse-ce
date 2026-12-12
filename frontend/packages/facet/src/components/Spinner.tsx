import { HTMLAttributes } from "react";
import { cn } from "../utils/cn";

export interface SpinnerProps extends HTMLAttributes<HTMLDivElement> {
  size?: "sm" | "md" | "lg";
}

const sizeClasses = {
  sm: "w-4 h-4 border-2",
  md: "w-6 h-6 border-2",
  lg: "w-8 h-8 border-4",
} as const;

/** A circular affordance — one of the sanctioned exceptions to 0px. */
export function Spinner({ size = "md", className, ...props }: SpinnerProps) {
  return (
    <div
      role="status"
      aria-label="Loading"
      className={cn(
        "animate-spin rounded-full border-muted border-t-brand-orange motion-reduce:animate-none motion-reduce:opacity-60",
        sizeClasses[size],
        className
      )}
      {...props}
    />
  );
}
