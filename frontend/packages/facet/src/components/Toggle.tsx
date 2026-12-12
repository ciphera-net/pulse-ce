"use client";

import { cn } from "../utils/cn";

export interface ToggleProps {
  checked: boolean;
  onChange: () => void;
  className?: string;
  disabled?: boolean;
  /** Id placed on the underlying switch button. */
  id?: string;
  /** Accessible name for the switch when there is no visible label to point at. */
  "aria-label"?: string;
  /** Id of the element that labels the switch — prefer this when a visible label exists. */
  "aria-labelledby"?: string;
  /** Id of the element that describes the switch (supplementary help text). */
  "aria-describedby"?: string;
  /** Native form field name, forwarded onto the button element. */
  name?: string;
}

export function Toggle({
  checked,
  onChange,
  className,
  disabled,
  id,
  "aria-label": ariaLabel,
  "aria-labelledby": ariaLabelledBy,
  "aria-describedby": ariaDescribedBy,
  name,
}: ToggleProps) {
  return (
    <button
      type="button"
      role="switch"
      id={id}
      aria-checked={checked}
      aria-label={ariaLabel}
      aria-labelledby={ariaLabelledBy}
      aria-describedby={ariaDescribedBy}
      name={name}
      disabled={disabled}
      onClick={() => {
        if (!disabled) onChange();
      }}
      className={cn(
        "relative inline-flex h-6 w-11 flex-shrink-0 items-center rounded-none border border-transparent transition-colors duration-fast ease-apple focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring focus-visible:ring-offset-2 focus-visible:ring-offset-background disabled:opacity-50",
        checked ? "bg-primary" : "bg-input",
        className
      )}
    >
      <span
        className={cn(
          "pointer-events-none inline-block h-5 w-5 transform bg-white transition-transform duration-base ease-apple",
          checked ? "translate-x-5" : "translate-x-0"
        )}
      />
    </button>
  );
}
