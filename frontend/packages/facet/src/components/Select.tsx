"use client";

import * as React from "react";
import * as SelectPrimitive from "@radix-ui/react-select";
import { motion, AnimatePresence, useReducedMotion } from "framer-motion";
import { cva, type VariantProps } from "class-variance-authority";

import { cn } from "../utils/cn";
import { CheckIcon, ChevronDownIcon } from "../icons";
import { DURATION_FAST, EASE_APPLE } from "../motion";

/** A single choice in a {@link Select}. */
export interface SelectOption {
  value: string;
  label: string;
  /**
   * Muted text beside the label, on its line, inside the dropdown only: the trigger shows the label alone and
   * typeahead reads the label alone. It takes the room the label leaves and is cut with an ellipsis first.
   */
  detail?: string;
  /** Muted second line rendered under the label inside the dropdown. */
  description?: string;
  /** Leading glyph — shown in the item row and echoed in the trigger when selected. */
  icon?: React.ReactNode;
}

/**
 * A run of options under a heading.
 *
 * The heading is a Radix `Select.Label`: it is not selectable, it is skipped by
 * keyboard navigation and typeahead, and it carries no value. Reach for groups
 * when a flat list is long enough that a reader needs landmarks to scan it —
 * the site-timezone picker is the case this was built for.
 */
export interface SelectOptionGroup {
  label: string;
  options: SelectOption[];
}

// Trigger is styled to sit flush with `Input`: sharp, border-driven, single
// focus ring, destructive tone on error. `sm` is the compact filter-row size.
const selectTriggerVariants = cva(
  "flex w-full items-center justify-between gap-2 rounded-none border bg-transparent text-sm transition-colors duration-fast ease-apple focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-ring disabled:cursor-not-allowed disabled:opacity-50 [&>span]:min-w-0",
  {
    variants: {
      size: {
        default: "h-11 px-3.5 py-1",
        sm: "h-9 px-3",
      },
      invalid: {
        true: "border-destructive focus-visible:ring-destructive",
        false: "border-input",
      },
    },
    defaultVariants: { size: "default", invalid: false },
  }
);

export interface SelectProps
  extends VariantProps<typeof selectTriggerVariants> {
  /** Controlled value. Omit / empty to show the `placeholder`. */
  value?: string;
  /** Fired with the newly selected option value. */
  onChange?: (value: string) => void;
  /** A flat list of choices. Pass this or {@link SelectProps.groups}, not both. */
  options?: SelectOption[];
  /** Choices under headings. Pass this or {@link SelectProps.options}, not both. */
  groups?: SelectOptionGroup[];
  placeholder?: string;
  disabled?: boolean;
  /** Error message; renders below the trigger and wires `aria-describedby` + `aria-invalid` (like `Input`). */
  error?: string;
  /** Native form name — Radix renders a hidden input so the value posts. */
  name?: string;
  id?: string;
  className?: string;
  "aria-label"?: string;
  "aria-describedby"?: string;
}

/**
 * One row. Extracted so the flat and grouped branches cannot drift — a heading
 * should change what surrounds an option, never the option itself.
 */
function renderOption(opt: SelectOption) {
  return (
    <SelectPrimitive.Item
      key={opt.value}
      value={opt.value}
      className={cn(
        "relative flex w-full cursor-pointer select-none items-center gap-2.5 px-3 py-2 text-sm text-foreground outline-none transition-colors",
        "data-[highlighted]:bg-accent data-[highlighted]:text-accent-foreground",
        "data-[disabled]:pointer-events-none data-[disabled]:opacity-50"
      )}
    >
      {opt.icon && (
        <span className="flex shrink-0 items-center text-muted-foreground [&_svg]:size-4">
          {opt.icon}
        </span>
      )}
      <span className="flex min-w-0 flex-1 flex-col">
        {opt.detail ? (
          <span className="flex min-w-0 items-baseline gap-2">
            <SelectPrimitive.ItemText>{opt.label}</SelectPrimitive.ItemText>
            <span className="min-w-0 flex-1 truncate text-muted-foreground">{opt.detail}</span>
          </span>
        ) : (
          <SelectPrimitive.ItemText>{opt.label}</SelectPrimitive.ItemText>
        )}
        {opt.description && (
          <span className="truncate text-xs text-muted-foreground">
            {opt.description}
          </span>
        )}
      </span>
      <span className="ml-auto flex size-4 shrink-0 items-center justify-center">
        <SelectPrimitive.ItemIndicator>
          <CheckIcon className="size-4 text-brand-orange" />
        </SelectPrimitive.ItemIndicator>
      </span>
    </SelectPrimitive.Item>
  );
}

/**
 * Accessible select / dropdown built on `@radix-ui/react-select`.
 *
 * The trigger mirrors `Input` (sharp, `border-input`, single `ring-ring` focus
 * ring, `border-destructive` on error); the floating list is the sanctioned
 * floating-layer recipe — `facet-glass border` (the popover's fill letting the
 * page through, blurred, a hairline, a light shadow: facet.css), 0-radius. Highlighted rows fill with `bg-accent` and the selected row shows a
 * `CheckIcon` in brand orange (a control-state accent). Keyboard navigation,
 * typeahead, and screen-reader wiring (`combobox` → `listbox`/`option`) come
 * from Radix; `error` adds the message + `aria-describedby` link.
 */
const Select = React.forwardRef<HTMLButtonElement, SelectProps>(
  (
    {
      value,
      onChange,
      options,
      groups,
      placeholder,
      disabled,
      error,
      size,
      name,
      id,
      className,
      "aria-label": ariaLabel,
      "aria-describedby": ariaDescribedBy,
    },
    ref
  ) => {
    const autoId = React.useId();
    const errorId = error ? `${id ?? autoId}-error` : undefined;
    const describedBy =
      [ariaDescribedBy, errorId].filter(Boolean).join(" ") || undefined;

    // One flat view of the choices, whichever shape the caller passed. The
    // trigger has to find the selected option's label and icon, and it should
    // not care whether the list was grouped.
    const flatOptions = React.useMemo(
      () => (groups ? groups.flatMap((g) => g.options) : (options ?? [])),
      [groups, options]
    );
    const selected = value
      ? flatOptions.find((o) => o.value === value)
      : undefined;

    // Root's open state is ours to drive, not Radix's: AnimatePresence needs a
    // React-level mount/unmount signal for the exit animation, and Radix's own
    // Presence (gated by forceMount below) would otherwise remove the content
    // the instant `open` goes false, before the exit ever gets a frame.
    const [open, setOpen] = React.useState(false);
    const reducedMotion = useReducedMotion();
    const menuTransition = reducedMotion
      ? { duration: 0 }
      : { duration: DURATION_FAST, ease: EASE_APPLE };

    return (
      <SelectPrimitive.Root
        value={value}
        onValueChange={onChange}
        disabled={disabled}
        name={name}
        open={open}
        onOpenChange={setOpen}
      >
        <div className="w-full">
          <SelectPrimitive.Trigger
            ref={ref}
            id={id}
            aria-label={ariaLabel}
            aria-invalid={error ? true : undefined}
            aria-describedby={describedBy}
            className={cn(selectTriggerVariants({ size, invalid: !!error }), className)}
          >
            <span className="flex items-center gap-2 truncate">
              {selected?.icon && (
                <span className="flex shrink-0 items-center text-muted-foreground [&_svg]:size-4">
                  {selected.icon}
                </span>
              )}
              <span className={cn("truncate", !selected && "text-muted-foreground")}>
                {selected ? selected.label : placeholder}
              </span>
            </span>
            <SelectPrimitive.Icon asChild>
              <ChevronDownIcon className="size-4 shrink-0 text-muted-foreground" />
            </SelectPrimitive.Icon>
          </SelectPrimitive.Trigger>

          {error && (
            <p id={errorId} className="ml-1 mt-1 text-xs font-medium text-destructive">
              {error}
            </p>
          )}
        </div>

        <AnimatePresence>
          {open && (
            <SelectPrimitive.Portal>
              {/* asChild + forceMount hands presence to AnimatePresence above:
                  forceMount stops Radix's own Presence unmounting Content the
                  instant `open` flips, and asChild puts the CSS vars, ref, and
                  a11y/keyboard wiring Radix computes for this node directly
                  onto the motion.div rather than an extra wrapper element —
                  positioning (position="popper", --radix-select-* vars) and
                  keyboard/typeahead/pointer handling stay exactly Radix's. */}
              <SelectPrimitive.Content
                forceMount
                asChild
                position="popper"
                sideOffset={4}
                className={cn(
                  "relative z-50 max-h-[var(--radix-select-content-available-height)]",
                  "min-w-[var(--radix-select-trigger-width)] overflow-hidden",
                  "facet-glass rounded-none border text-popover-foreground"
                )}
              >
                <motion.div
                  initial={{ opacity: 0, y: 4, scale: 0.97 }}
                  animate={{ opacity: 1, y: 0, scale: 1 }}
                  exit={{ opacity: 0, y: 4, scale: 0.97 }}
                  transition={menuTransition}
                >
                  <SelectPrimitive.ScrollUpButton className="flex items-center justify-center py-1 text-muted-foreground">
                    <ChevronDownIcon className="size-4 rotate-180" />
                  </SelectPrimitive.ScrollUpButton>

                  <SelectPrimitive.Viewport>
                    {groups
                      ? groups.map((group) => (
                          <SelectPrimitive.Group key={group.label}>
                            {/* Micro-label caps: Geist semibold, never mono —
                                this is chrome, not machine data. */}
                            <SelectPrimitive.Label className="px-3 pb-1 pt-3 text-[10px] font-semibold uppercase tracking-wider text-muted-foreground/70">
                              {group.label}
                            </SelectPrimitive.Label>
                            {group.options.map(renderOption)}
                          </SelectPrimitive.Group>
                        ))
                      : (options ?? []).map(renderOption)}
                  </SelectPrimitive.Viewport>

                  <SelectPrimitive.ScrollDownButton className="flex items-center justify-center py-1 text-muted-foreground">
                    <ChevronDownIcon className="size-4" />
                  </SelectPrimitive.ScrollDownButton>
                </motion.div>
              </SelectPrimitive.Content>
            </SelectPrimitive.Portal>
          )}
        </AnimatePresence>
      </SelectPrimitive.Root>
    );
  }
);
Select.displayName = "Select";

export { Select, selectTriggerVariants };
