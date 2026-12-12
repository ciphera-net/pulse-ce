"use client";

import * as React from "react";
import { cn } from "../utils/cn";
import { authErrorDetail, type AuthErrorType } from "../utils/authErrors";
import { Button } from "./ui/button";
import { AlertTriangleIcon, GlobeIcon, LockIcon } from "../icons";

/** An action rendered by `AuthErrorState`. */
export interface AuthErrorAction {
  label: string;
  onClick: () => void;
}

export interface AuthErrorStateProps
  extends Omit<React.HTMLAttributes<HTMLDivElement>, "title"> {
  /** Which failure occurred. Drives icon, heading, explanation and retry affordance. */
  type: AuthErrorType;
  /** Overrides the vocabulary heading. Use only when the app knows strictly more. */
  title?: React.ReactNode;
  /** Overrides the vocabulary explanation. */
  description?: React.ReactNode;
  /**
   * The recovery action that actually fixes the failure — for a sign-in error
   * that means restarting the flow, not linking at a bare login URL.
   */
  primaryAction: AuthErrorAction;
  /** Optional quieter escape hatch (e.g. "Go to the homepage"). */
  secondaryAction?: AuthErrorAction;
  /**
   * Retry the same operation. Rendered only when the error type is retryable,
   * so callers never have to sniff a message string to decide.
   */
  onRetry?: () => void;
  /** Label for the retry control. */
  retryLabel?: string;
  /** Disables the actions and spins the primary button while recovery runs. */
  busy?: boolean;
}

const typeIcons: Record<AuthErrorType, React.ComponentType<{ className?: string }>> = {
  network: GlobeIcon,
  expired: LockIcon,
  stale_attempt: LockIcon,
  invalid: AlertTriangleIcon,
  server: AlertTriangleIcon,
};

/**
 * Full-page auth failure surface, shared by every Ciphera frontend so a failed
 * sign-in reads the same on Pulse and on ID.
 *
 * Copy comes from the `authErrors` vocabulary (`AUTH_ERROR_DETAILS`) — apps pass
 * a type, never a raw developer string like "Invalid state". The retry control
 * is derived from the type's `retryable` flag, which is what removes the need to
 * inspect an error message to decide which buttons to draw.
 *
 * Sharp Facet grammar: `rounded-none`, 1px hairline border, alpha-wash icon
 * chip, `Button` for the real action and a `link`-variant button for the escape
 * hatch. Announced with `role="alert"`, and the heading labels the region.
 *
 * @example
 * <AuthErrorState
 *   type="stale_attempt"
 *   primaryAction={{ label: "Start sign-in again", onClick: restart }}
 *   secondaryAction={{ label: "Back to the homepage", onClick: goHome }}
 * />
 */
const AuthErrorState = React.forwardRef<HTMLDivElement, AuthErrorStateProps>(
  (
    {
      type,
      title,
      description,
      primaryAction,
      secondaryAction,
      onRetry,
      retryLabel = "Try again",
      busy = false,
      className,
      ...props
    },
    ref
  ) => {
    const detail = authErrorDetail(type);
    const Icon = typeIcons[type] ?? AlertTriangleIcon;
    const baseId = React.useId();
    const titleId = `${baseId}-title`;
    const bodyId = `${baseId}-body`;
    const showRetry = detail.retryable && !!onRetry;

    return (
      <div
        ref={ref}
        className={cn("flex min-h-screen items-center justify-center p-4", className)}
        {...props}
      >
        <div
          role="alert"
          aria-labelledby={titleId}
          aria-describedby={bodyId}
          className="w-full max-w-md rounded-none border border-border bg-card p-8 text-center"
        >
          <div className="mx-auto flex h-12 w-12 items-center justify-center rounded-none bg-destructive/10">
            <Icon className="h-6 w-6 text-destructive" />
          </div>

          <h1 id={titleId} className="mt-5 text-lg font-medium text-foreground">
            {title ?? detail.title}
          </h1>

          <p id={bodyId} className="mt-2 text-sm text-muted-foreground">
            {description ?? detail.description}
          </p>

          <div className="mt-6 flex flex-col gap-2">
            <Button onClick={primaryAction.onClick} isLoading={busy} disabled={busy}>
              {primaryAction.label}
            </Button>

            {showRetry && (
              <Button variant="outline" onClick={onRetry} disabled={busy}>
                {retryLabel}
              </Button>
            )}

            {secondaryAction && (
              <Button variant="link" onClick={secondaryAction.onClick} disabled={busy}>
                {secondaryAction.label}
              </Button>
            )}
          </div>
        </div>
      </div>
    );
  }
);
AuthErrorState.displayName = "AuthErrorState";

export { AuthErrorState };
