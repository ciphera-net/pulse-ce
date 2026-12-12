import { useEffect, useId, useRef, useState, type ReactNode } from "react";
import { Button, Modal } from "@ciphera-net/facet";
import { HoldToConfirm } from "./HoldToConfirm";

export interface HoldDialogProps {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  /**
   * A question: "Delete Pulse?", "Remove member?". A node (an icon before the words) is drawn in the same heading and
   * names the dialog the same way; build it from phrasing content (a span), since it sits inside an h3.
   */
  title: ReactNode;
  /** The consequence in a sentence or two; read out as the dialog's description. */
  description?: ReactNode;
  /** Anything else the action needs: what goes with it, a picker, a password field. */
  children?: ReactNode;
  /** The hold's label: "Hold to delete", "Hold to remove". */
  holdLabel: string;
  /** Drawn before the label. A bin only where something is deleted. */
  icon?: ReactNode;
  /** Off until the action is ready: a module chosen, a new owner picked, a password typed. */
  disabled?: boolean;
  /**
   * Runs when the hold completes. Defer the destructive request inside it with
   * `useUndo().defer`. Return a promise for a step that must finish first (a
   * password check that yields a token): the dialog shows it working, closes
   * when it resolves, and stays open if it throws, so the error can be shown
   * through `error`.
   */
  onConfirm: () => void | Promise<void>;
  /** A failed pre-step, shown above the buttons. */
  error?: ReactNode;
  cancelLabel?: string;
  /** The hold's label while `onConfirm`'s promise runs. Default "Checking…". */
  busyLabel?: string;
  className?: string;
}

/**
 * The confirm dialog for a destructive action: the consequence, any input it
 * needs, then [Cancel] [Hold to …] as two equal columns. Facet's Modal does
 * not restore focus on close, so the opener is remembered and refocused here
 * (guarded: confirming often removes the row whose button opened it).
 */
export function HoldDialog({
  open,
  onOpenChange,
  title,
  description,
  children,
  holdLabel,
  icon,
  disabled = false,
  onConfirm,
  error,
  cancelLabel = "Cancel",
  busyLabel = "Checking…",
  className,
}: HoldDialogProps) {
  const descriptionId = useId();
  const [busy, setBusy] = useState(false);
  const opener = useRef<HTMLElement | null>(null);

  useEffect(() => {
    if (open) {
      opener.current = document.activeElement instanceof HTMLElement ? document.activeElement : null;
      return;
    }
    setBusy(false);
    const el = opener.current;
    opener.current = null;
    if (el && document.contains(el)) el.focus();
  }, [open]);

  const close = () => {
    if (!busy) onOpenChange(false);
  };

  const confirm = () => {
    // A synchronous throw propagates (a bug, never swallowed) and the dialog
    // stays open. A rejected promise keeps it open too: the caller has set
    // `error` to say what went wrong before rejecting.
    const result = onConfirm();
    if (result && typeof (result as Promise<void>).then === "function") {
      setBusy(true);
      (result as Promise<void>).then(
        () => {
          setBusy(false);
          onOpenChange(false);
        },
        () => setBusy(false),
      );
    } else {
      onOpenChange(false);
    }
  };

  return (
    <Modal
      isOpen={open}
      onClose={close}
      title={title}
      showCloseButton={false}
      className={["max-w-[440px]", className ?? ""].join(" ")}
      aria-describedby={description ? descriptionId : undefined}
    >
      <div className="flex flex-col gap-4" data-hold-dialog="">
        {description && (
          <div id={descriptionId} className="text-sm text-muted-foreground">
            {description}
          </div>
        )}
        {children}
        {error && (
          <p role="alert" className="text-sm text-destructive">
            {error}
          </p>
        )}
        <div className="grid grid-cols-2 gap-2 pt-1">
          <Button variant="outline" className="text-sm" onClick={close} disabled={busy}>
            {cancelLabel}
          </Button>
          <HoldToConfirm className="w-full" disabled={disabled || busy} onConfirm={confirm}>
            {busy ? (
              busyLabel
            ) : (
              <>
                {icon}
                {holdLabel}
              </>
            )}
          </HoldToConfirm>
        </div>
      </div>
    </Modal>
  );
}
