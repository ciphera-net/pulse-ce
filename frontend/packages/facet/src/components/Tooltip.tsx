"use client";

import * as React from "react";
import * as TooltipPrimitive from "@radix-ui/react-tooltip";

import { cn } from "../utils/cn";

/**
 * Facet's standardized tooltip: a sharp, dark, bordered, elevated surface.
 * Built on Radix (`@radix-ui/react-tooltip`) so it is keyboard- and
 * screen-reader-accessible out of the box (`role="tooltip"`, focus + hover
 * triggers, dismiss on Escape). No arrow — the bordered rectangle is the
 * Facet idiom. Use this everywhere instead of hand-rolled portal tooltips.
 */
export const tooltipContentClassName =
  "facet-glass-dark z-50 max-w-xs select-none rounded-none border px-3 py-2 text-xs font-medium leading-snug text-neutral-100";

export interface TooltipProps {
  /** Tooltip body. When empty/nullish (or `disabled`), only the trigger renders. */
  content: React.ReactNode;
  /** The element the tooltip is anchored to. */
  children: React.ReactNode;
  side?: "top" | "right" | "bottom" | "left";
  align?: "start" | "center" | "end";
  /** Hover/focus open delay in ms. */
  delayDuration?: number;
  sideOffset?: number;
  /** Render the trigger as its child element (Radix Slot). Default true. */
  asChild?: boolean;
  /** Skip the tooltip entirely; renders the trigger alone. */
  disabled?: boolean;
  /** Override classes on the content surface. */
  className?: string;
}

export function Tooltip({
  content,
  children,
  side = "top",
  align = "center",
  delayDuration = 200,
  sideOffset = 6,
  asChild = true,
  disabled = false,
  className,
}: TooltipProps) {
  if (disabled || content == null || content === "") return <>{children}</>;

  return (
    <TooltipPrimitive.Provider delayDuration={delayDuration}>
      <TooltipPrimitive.Root>
        <TooltipPrimitive.Trigger asChild={asChild}>{children}</TooltipPrimitive.Trigger>
        <TooltipPrimitive.Portal>
          <TooltipPrimitive.Content
            side={side}
            align={align}
            sideOffset={sideOffset}
            className={cn(tooltipContentClassName, className)}
          >
            {content}
          </TooltipPrimitive.Content>
        </TooltipPrimitive.Portal>
      </TooltipPrimitive.Root>
    </TooltipPrimitive.Provider>
  );
}

Tooltip.displayName = "Tooltip";
