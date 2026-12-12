export const AUTH_ERROR_MESSAGES = {
  SESSION_EXPIRED: "Session expired, please sign in again.",
  INVALID_CREDENTIALS: "Invalid credentials",
  RATE_LIMITED: "Too many requests. Please wait a moment and try again.",
  NETWORK: "Network error, please try again.",
  // * A sign-in attempt that can no longer be completed: it was started too long
  // * ago, or it was superseded by a newer attempt in another tab. Distinct from
  // * SESSION_EXPIRED — nothing was ever signed in, so "sign in again" would be
  // * misleading. The only cure is starting the flow over.
  LOGIN_ATTEMPT_STALE: "This sign-in attempt is no longer valid. Please start again.",
  GENERIC: "Something went wrong, please try again.",
} as const;

export function authMessageFromStatus(status: number): string {
  if (status === 401) return AUTH_ERROR_MESSAGES.SESSION_EXPIRED;
  if (status === 403) return AUTH_ERROR_MESSAGES.INVALID_CREDENTIALS;
  if (status === 429) return AUTH_ERROR_MESSAGES.RATE_LIMITED;
  if (status >= 500) return AUTH_ERROR_MESSAGES.GENERIC;
  return AUTH_ERROR_MESSAGES.GENERIC;
}

export type AuthErrorType = "network" | "expired" | "invalid" | "server" | "stale_attempt";

export function authMessageFromErrorType(type: AuthErrorType): string {
  switch (type) {
    case "expired":
      return AUTH_ERROR_MESSAGES.SESSION_EXPIRED;
    case "invalid":
      return AUTH_ERROR_MESSAGES.INVALID_CREDENTIALS;
    case "network":
      return AUTH_ERROR_MESSAGES.NETWORK;
    case "stale_attempt":
      return AUTH_ERROR_MESSAGES.LOGIN_ATTEMPT_STALE;
    case "server":
    default:
      return AUTH_ERROR_MESSAGES.GENERIC;
  }
}

/** Heading + explanation for a full-page auth error surface (`AuthErrorState`). */
export interface AuthErrorDetail {
  /** Short human heading — never a developer string. */
  title: string;
  /** One or two sentences explaining what happened and what to do. */
  description: string;
  /** Whether retrying the same operation can plausibly succeed. */
  retryable: boolean;
}

// * The single place the estate decides how each failure is described to a
// * person. Apps pick a type; they never author their own auth copy.
export const AUTH_ERROR_DETAILS: Record<AuthErrorType, AuthErrorDetail> = {
  network: {
    title: "Can't reach the server",
    description:
      "Check your connection and try again. Nothing was changed on your account.",
    retryable: true,
  },
  expired: {
    title: "Your session expired",
    description: "You've been signed out for security. Sign in again to continue.",
    retryable: false,
  },
  invalid: {
    title: "We couldn't sign you in",
    description: "Those credentials weren't accepted. Please try signing in again.",
    retryable: false,
  },
  stale_attempt: {
    title: "This sign-in link has expired",
    description:
      "The attempt took too long, or a newer one replaced it. Starting again takes a second.",
    retryable: false,
  },
  server: {
    title: "Something went wrong",
    description:
      "The sign-in service didn't respond as expected. Please try again in a moment.",
    retryable: true,
  },
};

export function authErrorDetail(type: AuthErrorType): AuthErrorDetail {
  return AUTH_ERROR_DETAILS[type] ?? AUTH_ERROR_DETAILS.server;
}

export function getAuthErrorMessage(error: unknown): string {
  if (!error) return AUTH_ERROR_MESSAGES.GENERIC;
  const err = error as { status?: number; name?: string; message?: string };
  if (typeof err.status === "number") return authMessageFromStatus(err.status);
  if (err.name === "AbortError") return AUTH_ERROR_MESSAGES.NETWORK;
  if (
    err instanceof Error &&
    (err.name === "TypeError" || /fetch|network|failed to fetch/i.test(err.message || ""))
  ) {
    return AUTH_ERROR_MESSAGES.NETWORK;
  }
  return AUTH_ERROR_MESSAGES.GENERIC;
}
