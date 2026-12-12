import {
  createContext,
  useCallback,
  useContext,
  useEffect,
  useMemo,
  useRef,
  useState,
  type ReactNode,
} from "react";
import { DURATION_FAST, EASE_APPLE } from "@ciphera-net/facet";

const ENTER = `facet-hold-enter ${Math.round(DURATION_FAST * 1000)}ms cubic-bezier(${EASE_APPLE.join(", ")})`;

/**
 * A confirmed action whose request has NOT been sent yet. The app hides the
 * item at once (optimistic) and calls `defer`; the request goes out only when
 * the Undo window runs out.
 */
export interface DeferredAction {
  /**
   * What the bar says, in the past tense: "Site deleted", "Member removed".
   * A long message wraps onto more lines; the bar keeps its width.
   */
  message: string;
  /**
   * Sends the request. Called exactly once: when the window runs out, when
   * another action is confirmed (the earlier one is sent at once), when the
   * page is hidden or left, or when the provider unmounts.
   *
   * 🔴 With `keepalive: true` the page may be gone a moment later, so the
   * request must START SYNCHRONOUSLY: call `fetch(url, { keepalive: true, … })`
   * before any `await`. A token refresh or other await in front of it means
   * the request may never leave, and a confirmed action silently never happens.
   */
  commit: (options: { keepalive: boolean }) => unknown;
  /** Undo was pressed: put back what the confirm hid. Nothing is sent. */
  onUndo?: () => void;
  /** The request succeeded (`commit`'s promise resolved, or it returned a value). */
  onCommitted?: (result: unknown) => void;
  /** The request failed: put the item back and say so. Never swallow it. */
  onError?: (error: unknown) => void;
}

export interface UndoContextValue {
  /** Shows the Undo bar for `action`; sends any action already waiting first. */
  defer: (action: DeferredAction) => void;
  /** Sends whatever is waiting, now (before a sign-out, say). */
  flush: () => void;
}

const UndoContext = createContext<UndoContextValue | null>(null);

export function useUndo(): UndoContextValue {
  const ctx = useContext(UndoContext);
  if (!ctx) throw new Error("useUndo must be used inside <UndoProvider>");
  return ctx;
}

interface Pending {
  id: number;
  action: DeferredAction;
  settled: boolean;
}

export interface UndoProviderProps {
  children: ReactNode;
  /** How long the Undo bar stays before the request is sent, in ms. Default 6000. */
  windowMs?: number;
  /** The Undo button's label. Default "Undo". */
  undoLabel?: string;
}

function settle(p: Pending, keepalive: boolean) {
  if (p.settled) return;
  p.settled = true;
  const { commit, onCommitted, onError } = p.action;
  let result: unknown;
  try {
    result = commit({ keepalive });
  } catch (error) {
    onError?.(error);
    return;
  }
  if (result && typeof (result as Promise<unknown>).then === "function") {
    (result as Promise<unknown>).then(
      (value) => onCommitted?.(value),
      (error) => onError?.(error),
    );
  } else {
    onCommitted?.(result);
  }
}

/**
 * One Undo bar for the whole app. Mount it once, high enough that it survives
 * route changes: a delete that navigates away (a site, a team) keeps its Undo.
 *
 * - One action waits at a time. Confirming another sends the first at once,
 *   so nothing confirmed is ever dropped.
 * - The window pauses while the pointer is on the bar. Focus does not pause
 *   it: the bar takes focus itself when the confirm removed the focused row,
 *   and a pause on focus would then hold the action forever.
 * - Hiding or leaving the page sends what is waiting with `keepalive`.
 */
export function UndoProvider({ children, windowMs = 6000, undoLabel = "Undo" }: UndoProviderProps) {
  const [pending, setPending] = useState<Pending | null>(null);
  const pendingRef = useRef<Pending | null>(null);
  const nextId = useRef(1);

  const show = useCallback((p: Pending | null) => {
    pendingRef.current = p;
    setPending(p);
  }, []);

  const commitWaiting = useCallback(
    (keepalive: boolean) => {
      const p = pendingRef.current;
      if (!p) return;
      show(null);
      settle(p, keepalive);
    },
    [show],
  );

  const defer = useCallback(
    (action: DeferredAction) => {
      const earlier = pendingRef.current;
      if (earlier) settle(earlier, false);
      show({ id: nextId.current++, action, settled: false });
    },
    [show],
  );

  const flush = useCallback(() => commitWaiting(false), [commitWaiting]);

  const undo = useCallback(
    (id: number) => {
      const p = pendingRef.current;
      if (!p || p.id !== id || p.settled) return;
      p.settled = true;
      show(null);
      p.action.onUndo?.();
    },
    [show],
  );

  const expire = useCallback(
    (id: number) => {
      const p = pendingRef.current;
      if (!p || p.id !== id) return;
      commitWaiting(false);
    },
    [commitWaiting],
  );

  // Leaving or hiding the page sends what is waiting. `visibilitychange` is
  // the last event a phone reliably delivers before it discards a tab;
  // `pagehide` covers a desktop close, a reload and an external navigation.
  // Switching tabs therefore ends the Undo window early: the price of never
  // losing a confirmed action.
  useEffect(() => {
    const onHide = () => commitWaiting(true);
    const onVisibility = () => {
      if (document.visibilityState === "hidden") commitWaiting(true);
    };
    window.addEventListener("pagehide", onHide);
    document.addEventListener("visibilitychange", onVisibility);
    return () => {
      window.removeEventListener("pagehide", onHide);
      document.removeEventListener("visibilitychange", onVisibility);
      // Unmounting (signing out, a hard teardown) sends it too.
      commitWaiting(true);
    };
  }, [commitWaiting]);

  const value = useMemo(() => ({ defer, flush }), [defer, flush]);

  return (
    <UndoContext.Provider value={value}>
      {children}
      {pending && (
        <UndoBar
          key={pending.id}
          message={pending.action.message}
          windowMs={windowMs}
          undoLabel={undoLabel}
          onUndo={() => undo(pending.id)}
          onExpire={() => expire(pending.id)}
        />
      )}
    </UndoContext.Provider>
  );
}

// The app's own `primary`, so each app's check is its own colour.
function CheckIcon() {
  return (
    <svg viewBox="0 0 16 16" width="16" height="16" aria-hidden="true" className="shrink-0 text-primary">
      <circle cx="8" cy="8" r="8" fill="currentColor" />
      <path d="M4.75 8.25 7 10.5l4.25-4.75" fill="none" stroke="white" strokeWidth="1.6" strokeLinecap="round" strokeLinejoin="round" />
    </svg>
  );
}

function UndoIcon() {
  return (
    <svg viewBox="0 0 16 16" width="16" height="16" aria-hidden="true" className="shrink-0">
      <path d="M3.5 4v3.25h3.25" fill="none" stroke="currentColor" strokeWidth="1.5" strokeLinecap="round" strokeLinejoin="round" />
      <path d="M3.9 7.1A4.75 4.75 0 1 1 4.6 11.4" fill="none" stroke="currentColor" strokeWidth="1.5" strokeLinecap="round" />
    </svg>
  );
}

/**
 * The bar. Its timer arms once per action (the parent keys it by id) and
 * reads nothing from props after that, so a re-render never restarts it. The
 * countdown and the draining fill pause together, on hover only.
 */
function UndoBar({
  message,
  windowMs,
  undoLabel,
  onUndo,
  onExpire,
}: {
  message: string;
  windowMs: number;
  undoLabel: string;
  onUndo: () => void;
  onExpire: () => void;
}) {
  const [paused, setPaused] = useState(false);
  const remaining = useRef(windowMs);
  const startedAt = useRef(0);
  const expireRef = useRef(onExpire);
  expireRef.current = onExpire;
  const buttonRef = useRef<HTMLButtonElement>(null);

  useEffect(() => {
    if (paused) return;
    startedAt.current = Date.now();
    const t = setTimeout(() => expireRef.current(), remaining.current);
    return () => {
      clearTimeout(t);
      remaining.current = Math.max(0, remaining.current - (Date.now() - startedAt.current));
    };
  }, [paused]);

  // The confirm usually removes the very row whose button had focus. If focus
  // fell to the page, give it to Undo so a keyboard user can reach it.
  useEffect(() => {
    const a = document.activeElement;
    if (!a || a === document.body) buttonRef.current?.focus({ preventScroll: true });
  }, []);

  return (
    <div
      data-undo-bar=""
      className="fixed inset-x-0 z-[100] mx-auto w-[min(420px,calc(100vw-32px))]"
      style={{ bottom: "calc(1.5rem + env(safe-area-inset-bottom, 0px))" }}
      onPointerEnter={(e) => {
        // A touch has no hover: a tap on the bar is a tap on Undo or nothing.
        if (e.pointerType !== "touch") setPaused(true);
      }}
      onPointerLeave={() => setPaused(false)}
    >
      {/* Glass, as every pop-up of Facet's is (facet.css, `.facet-glass`, Facet 0.25.7): the class carries the
          fill, the hairline's colour, the blur and the shadow, so the bar names none of them. The blur sits on the
          bar itself and fades in with it. */}
      <div className="facet-glass facet-hold-enter flex w-full items-center justify-between gap-4 border px-3 py-2 text-sm text-foreground">
        {/* The message wraps rather than cutting its end (often an id); a word
            too long for a line breaks, so the bar never grows sideways. The
            check stays centred beside it, as Undo does. */}
        <span role="status" aria-live="polite" className="flex min-w-0 items-center gap-2">
          <CheckIcon />
          <span className="min-w-0 break-words">{message}</span>
        </span>
        <button
          ref={buttonRef}
          type="button"
          onClick={onUndo}
          className="relative isolate inline-flex h-8 shrink-0 items-center gap-1.5 overflow-hidden border border-foreground bg-foreground px-3 text-sm font-medium text-background outline-none focus-visible:ring-2 focus-visible:ring-ring focus-visible:ring-offset-2 focus-visible:ring-offset-background"
        >
          <UndoIcon />
          {undoLabel}
          {/* The time left, draining right to left; paused with the timer. */}
          <span
            aria-hidden="true"
            className="facet-hold-drain absolute inset-y-0 right-0 bg-background/25"
            style={{ animationDuration: `${windowMs}ms`, animationPlayState: paused ? "paused" : "running" }}
          />
        </button>
      </div>
      <style>{`
        @keyframes facet-hold-drain { from { width: 0% } to { width: 100% } }
        @keyframes facet-hold-enter { from { opacity: 0; transform: translateY(8px) } to { opacity: 1; transform: none } }
        .facet-hold-drain { width: 100%; animation-name: facet-hold-drain; animation-timing-function: linear; animation-fill-mode: forwards; }
        .facet-hold-enter { animation: ${ENTER}; }
        @media (prefers-reduced-motion: reduce) { .facet-hold-enter { animation: none } }
      `}</style>
    </div>
  );
}
