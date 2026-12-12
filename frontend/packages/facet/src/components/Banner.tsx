"use client";

import * as React from "react";
import { cn } from "../utils/cn";
import { AlertTriangleIcon, BellIcon, CheckCircleIcon, XIcon } from "../icons";

export type BannerTone = "info" | "warning" | "danger" | "neutral";

export interface BannerProps extends Omit<React.HTMLAttributes<HTMLDivElement>, "title"> {
  /** Tone drives the alpha-wash surface, hairline border, icon, and ARIA role. */
  tone?: BannerTone;
  /** Primary line — `text-sm font-medium`. Announced as the region's label. */
  title: React.ReactNode;
  /** Optional supporting copy under the title — `text-sm text-muted-foreground`. */
  children?: React.ReactNode;
  /** Right-aligned slot for an action (e.g. a `<Button>`). */
  action?: React.ReactNode;
  /** When provided, renders a trailing dismiss button (`XIcon`) wired to this handler. */
  onDismiss?: () => void;
}

interface ToneStyle {
  /** Container surface + hairline border classes. */
  surface: string;
  /** Icon accent colour. */
  accent: string;
  /** Phosphor icon for the tone (from the package alias table). */
  Icon: React.ComponentType<{ className?: string }>;
  /** Non-danger/warning tones announce politely; warning/danger interrupt. */
  role: "status" | "alert";
}

// Alpha-wash surfaces on semantic tokens only. `info` uses brand-orange (never a
// blue "info" hue — orange is the only accent in the Facet palette); `danger`
// uses the `destructive` coral token; `warning` reuses the amber tone recipe
// shared with Badge/Toast; `neutral` is a faint white wash on the hairline border.
// Icon + role mirror the transient Toast so the two alert primitives read alike.
const toneStyles: Record<BannerTone, ToneStyle> = {
  info: {
    surface: "bg-brand-orange/10 border-brand-orange/30",
    accent: "text-brand-orange",
    Icon: CheckCircleIcon,
    role: "status",
  },
  warning: {
    surface: "bg-amber-500/10 border-amber-500/30",
    accent: "text-amber-400",
    Icon: AlertTriangleIcon,
    role: "alert",
  },
  danger: {
    surface: "bg-destructive/10 border-destructive/30",
    accent: "text-destructive",
    Icon: AlertTriangleIcon,
    role: "alert",
  },
  neutral: {
    surface: "bg-white/[0.04] border-border",
    accent: "text-muted-foreground",
    Icon: BellIcon,
    role: "status",
  },
};

/**
 * Persistent inline alert — the resting-surface counterpart to the transient
 * `Toast`. Fills the gap for messages that must stay on the page (billing
 * trouble, delivery failures, zero-knowledge notices, onboarding prompts).
 *
 * Sharp Facet grammar: `rounded-none`, a 1px hairline border, an alpha-wash
 * surface per tone, and a leading Phosphor icon. Layout is icon + title (with
 * optional muted body) on the left and a right-aligned cluster for the `action`
 * slot and the dismiss button.
 *
 * Accessibility: `info`/`neutral` render `role="status"` (polite); `warning`/
 * `danger` render `role="alert"` (assertive). The title labels the region via
 * `aria-labelledby` and body copy is linked with `aria-describedby`. The dismiss
 * control is a native `<button aria-label="Dismiss">`, so Enter/Space activation
 * and focus order come for free.
 *
 * @example
 * <Banner tone="danger" title="Payment failed" onDismiss={() => setShown(false)}>
 *   Update your card to keep your subscription active.
 * </Banner>
 */
const Banner = React.forwardRef<HTMLDivElement, BannerProps>(
  ({ tone = "info", title, children, action, onDismiss, className, ...props }, ref) => {
    const { surface, accent, Icon, role } = toneStyles[tone];
    const baseId = React.useId();
    const titleId = `${baseId}-title`;
    const bodyId = children ? `${baseId}-body` : undefined;

    return (
      <div
        ref={ref}
        role={role}
        aria-labelledby={titleId}
        aria-describedby={bodyId}
        className={cn(
          "relative flex items-start gap-3 rounded-none border p-4 transition-colors",
          surface,
          className
        )}
        {...props}
      >
        <Icon className={cn("mt-0.5 h-4 w-4 shrink-0", accent)} />

        <div className="min-w-0 flex-1">
          <div id={titleId} className="text-sm font-medium text-foreground">
            {title}
          </div>
          {children != null && children !== false && (
            <div id={bodyId} className="mt-1 text-sm text-muted-foreground">
              {children}
            </div>
          )}
        </div>

        {(action || onDismiss) && (
          <div className="-mt-0.5 flex shrink-0 items-center gap-2">
            {action}
            {onDismiss && (
              <button
                type="button"
                aria-label="Dismiss"
                onClick={onDismiss}
                className="shrink-0 rounded-none p-0.5 text-muted-foreground transition-colors hover:text-foreground focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-ring"
              >
                <XIcon className="h-4 w-4" />
              </button>
            )}
          </div>
        )}
      </div>
    );
  }
);
Banner.displayName = "Banner";

export { Banner };
