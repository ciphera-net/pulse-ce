"use client";

import * as React from "react";

import { cn } from "../utils/cn";
import { CheckIcon } from "../icons";

export interface CheckboxProps {
  /** Controlled checked state. Ignored for the visual mark when `indeterminate` is set. */
  checked: boolean;
  /** Called on activation (click, Space, Enter, or label click) when not disabled. */
  onChange: () => void;
  /** Renders the tri-state "mixed" mark and reports `aria-checked="mixed"`. */
  indeterminate?: boolean;
  /** Optional clickable label rendered to the right of the box (text-sm). */
  label?: React.ReactNode;
  /** Id for the control; a stable one is generated when omitted. */
  id?: string;
  disabled?: boolean;
  /** Merged onto the box element via `cn`. */
  className?: string;
}

/**
 * Squared tri-state checkbox — a `role="checkbox"` button, never a native
 * `<input>` or Radix. The box is `size-4`, `rounded-none`, `border-input` on a
 * transparent surface; the checked and indeterminate states fill with
 * `bg-primary` and a white mark (the control-state accent, the same
 * `bg-primary` used for Toggle-on). Space and Enter toggle via native button
 * activation; when a `label` is given, clicking it toggles too and names the
 * control via `aria-labelledby`.
 *
 * `aria-checked` reports `"mixed"` while `indeterminate`, otherwise the boolean
 * `checked`. State is fully controlled — `onChange` fires the intent and the
 * parent owns the next value (mirrors `Toggle`).
 *
 * @example
 * <Checkbox
 *   checked={agreed}
 *   onChange={() => setAgreed((v) => !v)}
 *   label="I accept the terms"
 * />
 *
 * @example
 * // Tri-state parent driven by its children
 * <Checkbox
 *   checked={allSelected}
 *   indeterminate={someSelected && !allSelected}
 *   onChange={toggleAll}
 *   label="Select all"
 * />
 */
const Checkbox = React.forwardRef<HTMLButtonElement, CheckboxProps>(
  ({ checked, onChange, indeterminate = false, label, id, disabled = false, className }, ref) => {
    const reactId = React.useId();
    const boxId = id ?? reactId;
    const labelId = label != null ? `${boxId}-label` : undefined;
    const filled = checked || indeterminate;

    const box = (
      <button
        ref={ref}
        id={boxId}
        type="button"
        role="checkbox"
        aria-checked={indeterminate ? "mixed" : checked}
        aria-labelledby={labelId}
        disabled={disabled}
        onClick={() => {
          if (!disabled) onChange();
        }}
        className={cn(
          "inline-flex size-4 shrink-0 items-center justify-center rounded-none border transition-colors duration-fast ease-apple focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-offset-0 ring-ring disabled:cursor-not-allowed disabled:opacity-50",
          filled ? "border-primary bg-primary" : "border-input bg-transparent",
          className
        )}
      >
        {indeterminate ? (
          // No MinusIcon in the sanctioned alias table — a sharp 2px bar is the
          // rounded-none-compliant equivalent (same white mark as the check).
          <span className="h-0.5 w-2.5 rounded-none bg-white" />
        ) : checked ? (
          <CheckIcon weight="bold" className="size-3.5 text-white" />
        ) : null}
      </button>
    );

    if (label == null) return box;

    // The box sits on the label's FIRST LINE, not the middle of the whole
    // label: `items-start`, with the box centred in a one-line-tall slot
    // (`h-5` = the `text-sm` line). A one-line label renders exactly as with
    // `items-center` (the box 2px from the top either way); a label that wraps,
    // or carries a description under its title, keeps the box beside the title
    // instead of floating between the lines.
    return (
      <div className="inline-flex items-start gap-2">
        <span className="flex h-5 shrink-0 items-center">{box}</span>
        <label
          id={labelId}
          htmlFor={boxId}
          className={cn(
            "select-none text-sm",
            disabled ? "cursor-not-allowed opacity-50" : "cursor-pointer"
          )}
        >
          {label}
        </label>
      </div>
    );
  }
);
Checkbox.displayName = "Checkbox";

export { Checkbox };
