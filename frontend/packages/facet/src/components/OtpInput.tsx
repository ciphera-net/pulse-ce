"use client";

import { useRef, type ClipboardEvent, type KeyboardEvent } from "react";
import { cn } from "../utils/cn";

export interface OtpInputProps {
  value: string[];
  onChange: (digits: string[]) => void;
  /**
   * Fired once all `length` digits are present. The `code` argument is the
   * authoritative value — read it, not your own state: the matching `onChange`
   * may not have committed by the time this runs.
   */
  onComplete: (code: string) => void;
  disabled?: boolean;
  length?: number;
}

export function OtpInput({ value, onChange, onComplete, disabled, length = 6 }: OtpInputProps) {
  const refs = useRef<Array<HTMLInputElement | null>>([]);

  const set = (i: number, raw: string) => {
    const v = raw.replace(/\D/g, "").slice(-1);
    const next = [...value];
    next[i] = v;
    onChange(next);
    if (v && i < length - 1) refs.current[i + 1]?.focus();
    const code = next.join("");
    if (code.length === length && !next.includes("")) onComplete(code);
  };

  const onKey = (i: number, e: KeyboardEvent<HTMLInputElement>) => {
    if (e.key === "Backspace" && !value[i] && i > 0) refs.current[i - 1]?.focus();
  };

  const onPaste = (e: ClipboardEvent<HTMLInputElement>) => {
    e.preventDefault();
    const digits = e.clipboardData.getData("text").replace(/\D/g, "").slice(0, length).split("");
    if (!digits.length) return;
    const next = Array.from({ length }, (_, i) => digits[i] ?? "");
    onChange(next);
    if (digits.length === length) onComplete(next.join(""));
    refs.current[Math.min(digits.length, length - 1)]?.focus();
  };

  return (
    <div className="flex gap-2" role="group" aria-label="One-time code">
      {Array.from({ length }).map((_, i) => (
        <input
          key={i}
          ref={(el) => {
            refs.current[i] = el;
          }}
          type="text"
          inputMode="numeric"
          maxLength={1}
          // WebOTP autofill belongs on a single field; on all six it can
          // trigger duplicate autofill popups on some mobile browsers.
          autoComplete={i === 0 ? "one-time-code" : "off"}
          value={value[i] ?? ""}
          disabled={disabled}
          aria-label={`Digit ${i + 1}`}
          onChange={(e) => set(i, e.target.value)}
          onKeyDown={(e) => onKey(i, e)}
          onPaste={onPaste}
          className={cn(
            "h-12 w-full rounded-none border border-input bg-transparent text-center font-mono text-lg text-foreground outline-none transition-colors focus-visible:border-brand-orange focus-visible:ring-1 focus-visible:ring-ring disabled:opacity-50"
          )}
        />
      ))}
    </div>
  );
}
