"use client";

import * as React from "react";
import { Button } from "./ui/button";
import { Input } from "./ui/input";
import { StepIndicator } from "./Stepper";
import { CheckIcon } from "../icons";
import {
  Card,
  CardHeader,
  CardContent,
  CardHeading,
  CardTitle,
  CardDescription,
} from "./ui/card";

export interface RecoveryPhraseDisplayProps {
  /** The mnemonic to display. The word count is derived from it, never assumed. */
  phrase: string;
  /** Called once the user has confirmed the challenge words and ticked "saved". */
  onConfirmed: () => void;
  /**
   * Whether the phrase can actually get an account back TODAY.
   *
   * 🔴 Required, and deliberately not defaulted. This is service policy, not a
   * design-system concern: the consuming app owns the single constant that
   * decides it (id-frontend's `recoveryAvailable`) and passes it in. A default
   * here would let a consumer render the "this is the only way back in" promise
   * by omission — which is exactly the failure this prop exists to prevent, and
   * exactly what happened before 11-08-2026 when three surfaces each decided for
   * themselves and disagreed.
   *
   * When `false` the component states what is true instead: recovery is paused,
   * the password is currently the only way in, the phrase does nothing yet, and
   * it is still worth keeping because its wrap is already stored.
   */
  recoveryAvailable: boolean;
  /** Both must be passed together for the StepIndicator to render — flows
   *  (signup, recover) pass them; standalone contexts omit them so no
   *  meaningless "step 2 of 4" appears. */
  stageIndex?: number;
  total?: number;
  /**
   * How the user confirms they have the phrase.
   *
   * - `"retype"` (default): a second screen asks for 3 random words before the
   *   "saved it" box and Continue appear. The original behaviour.
   * - `"acknowledge"`: no second screen. The "saved it" box and Continue sit
   *   under the phrase itself; ticking the box is the whole confirmation.
   *   Owner decision 07-09-2026: the retype step goes from signup. It stays
   *   available here because a consumer that rotates a phrase inside an
   *   already-authenticated settings flow may still want the stronger check.
   */
  confirmation?: "retype" | "acknowledge";
}

/**
 * What the panel says while recovery is paused, in its two places: the status
 * box over the words and the warning under them. The downloaded file carries
 * the same two statements, so the file and the panel cannot disagree about a
 * paused recovery.
 */
const PAUSED_STATUS =
  "Account recovery is paused while we finish a security improvement. Your password is currently the only way into your account, and losing it means losing the account.";
const PAUSED_KEEP =
  "Keep this phrase anyway. It does nothing yet, and it is what will get you back into your account once recovery is switched on. Ciphera cannot reset your encryption keys.";

/** The downloaded file's name: anyone who finds the file later can tell what it is. */
const RECOVERY_PHRASE_FILE_NAME = "ciphera-recovery-phrase.txt";

/**
 * The text of the downloaded file: a title, one line on what the words do and
 * where to keep them, the numbered words, and the words again on one line.
 * The recovery page reads words only, so the last line is the one a person can
 * paste there; pasted, the numbered list would read every number as a word.
 *
 * The line is gated on `recoveryAvailable` like every claim in this file: while
 * recovery is paused the file carries the panel's paused statements instead.
 */
function recoveryPhraseFile(words: string[], recoveryAvailable: boolean): string {
  const line = recoveryAvailable
    ? `These ${words.length} words are the only way back into your Ciphera account if you forget your password. Keep them where only you can open them, such as a password manager.`
    : `${PAUSED_STATUS} ${PAUSED_KEEP}`;
  const numbered = words.map((word, i) => `${i + 1}. ${word}`).join("\n");
  return `Ciphera recovery phrase\n\n${line}\n\n${numbered}\n\nYou can paste this line where Ciphera asks for your recovery phrase:\n${words.join(" ")}\n`;
}

/** Copy and Download: two equal buttons side by side, in one style. */
const PHRASE_ACTION =
  "flex w-full items-center justify-center gap-2 rounded-none border border-border px-3 py-2.5 text-center text-sm font-medium text-neutral-300 transition-colors hover:bg-white/[0.04]";

/**
 * Displays a recovery phrase in a numbered grid — the count is derived from the
 * phrase, never hardcoded — and has the user confirm they saved it, either by
 * retyping 3 random words (`confirmation="retype"`) or by ticking a single box
 * (`confirmation="acknowledge"`).
 *
 * 🔑 The copy in here is safety-critical and is pinned by a source-text test
 * (`RecoveryPhraseDisplay.honesty.test.ts`). Every claim about what the phrase
 * can do is gated on `recoveryAvailable`. If you edit this file's wording, read
 * that test first — it asserts the claims, not the prose, and it exists because
 * the wording drifted apart across three surfaces once already.
 */
export function RecoveryPhraseDisplay({
  phrase,
  onConfirmed,
  recoveryAvailable,
  stageIndex,
  total,
  confirmation = "retype",
}: RecoveryPhraseDisplayProps) {
  const showSteps = stageIndex !== undefined && total !== undefined;
  const words = phrase.split(" ");

  // Pick 3 random word indices the user must confirm
  const challengeIndices = React.useMemo(() => {
    const indices: number[] = [];
    const pool = Array.from({ length: words.length }, (_, i) => i);
    // `splice` returns what it removed, so the drawn index comes back typed
    // rather than being read out of the pool and then deleted from it. A phrase
    // shorter than 3 words simply yields a shorter challenge instead of pushing
    // `undefined` — Facet compiles with `noUncheckedIndexedAccess`.
    for (let i = 0; i < 3 && pool.length > 0; i++) {
      const pick = Math.floor(Math.random() * pool.length);
      const [drawn] = pool.splice(pick, 1);
      if (drawn !== undefined) indices.push(drawn);
    }
    return indices.sort((a, b) => a - b);
  }, []); // eslint-disable-line react-hooks/exhaustive-deps

  const [confirmations, setConfirmations] = React.useState<Record<number, string>>({});
  // Which challenge inputs have been blurred — mismatch feedback only shows
  // after the user leaves a field, never while they're mid-word.
  const [touched, setTouched] = React.useState<Record<number, boolean>>({});
  const [saved, setSaved] = React.useState(false);
  const [showChallenge, setShowChallenge] = React.useState(false);
  const [copyState, setCopyState] = React.useState<"idle" | "copied" | "error">("idle");

  // Focus continuity (A2 pattern): this component mounts on a stage
  // transition (signup stage 2, recover step 4), and the caller's headingRef
  // points at its own unmounted titles — so the heading focus has to live
  // here, firing on mount and on the display↔challenge swap.
  const headingRef = React.useRef<HTMLHeadingElement>(null);
  React.useEffect(() => {
    headingRef.current?.focus();
  }, [showChallenge]);

  const handleCopy = async () => {
    try {
      await navigator.clipboard.writeText(phrase);
      setCopyState("copied");
      setTimeout(() => setCopyState("idle"), 2000);
    } catch {
      // Clipboard can be unavailable (insecure context) or denied. Surface it
      // rather than swallowing — the words stay on screen as a manual fallback.
      setCopyState("error");
      setTimeout(() => setCopyState("idle"), 4000);
    }
  };

  // The file is made here, in the browser, and nothing is sent anywhere: a text
  // Blob behind an object URL, saved by a link that carries the file's name.
  const handleDownload = () => {
    const url = URL.createObjectURL(
      new Blob([recoveryPhraseFile(words, recoveryAvailable)], { type: "text/plain" })
    );
    const a = document.createElement("a");
    a.href = url;
    a.download = RECOVERY_PHRASE_FILE_NAME;
    a.click();
    URL.revokeObjectURL(url);
  };

  const allCorrect = challengeIndices.every(
    (idx) => confirmations[idx]?.trim().toLowerCase() === words[idx]
  );

  // In acknowledge mode the box IS the confirmation; there are no words to match.
  const canProceed = confirmation === "acknowledge" ? saved : saved && allCorrect;

  // One checkbox, rendered in whichever screen carries the confirmation, so the
  // two modes cannot drift apart in wording or styling.
  const savedCheckbox = (
    <label className="flex items-start gap-3 cursor-pointer select-none">
      <span className="relative mt-0.5 flex size-4 shrink-0 items-center justify-center">
        <input
          type="checkbox"
          checked={saved}
          onChange={(e) => setSaved(e.target.checked)}
          className="peer size-4 appearance-none rounded-none border border-neutral-600 bg-white/[0.04] transition-colors checked:border-brand-orange checked:bg-brand-orange focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring focus-visible:ring-offset-2 focus-visible:ring-offset-background"
        />
        <CheckIcon
          weight="bold"
          className="pointer-events-none absolute size-3 text-white opacity-0 peer-checked:opacity-100"
        />
      </span>
      <span className="text-sm text-neutral-300">
        I have saved my recovery phrase in a safe place
      </span>
    </label>
  );

  if (confirmation === "retype" && showChallenge) {
    return (
      <Card className="w-full border-0 bg-transparent shadow-none">
        <CardHeader className="flex-col items-start justify-start gap-2.5 border-b-0 min-h-0 px-0 pt-0 pb-6">
          {showSteps && <StepIndicator total={total} current={stageIndex} className="mr-auto" />}
          <CardHeading>
            <CardTitle
              ref={headingRef}
              tabIndex={-1}
              className="text-[26px] leading-tight outline-none"
            >
              Confirm your recovery phrase
            </CardTitle>
            <CardDescription>
              Enter the requested words to verify you saved them correctly.
            </CardDescription>
          </CardHeading>
        </CardHeader>
        <CardContent className="space-y-5 px-0 pt-0">
          <div className="space-y-4">
            {challengeIndices.map((idx) => {
              const entered = (confirmations[idx] || "").trim();
              // Display-only comparison — the words are already client-side.
              const mismatch =
                touched[idx] === true &&
                entered !== "" &&
                entered.toLowerCase() !== words[idx];
              return (
                <div key={idx}>
                  <label className="block text-sm font-medium text-neutral-200 mb-1">
                    Word #{idx + 1}
                  </label>
                  <Input
                    type="text"
                    autoComplete="off"
                    autoCapitalize="none"
                    autoCorrect="off"
                    spellCheck={false}
                    value={confirmations[idx] || ""}
                    onChange={(e) =>
                      setConfirmations((prev) => ({
                        ...prev,
                        [idx]: e.target.value,
                      }))
                    }
                    onBlur={() => setTouched((prev) => ({ ...prev, [idx]: true }))}
                    error={mismatch ? `Doesn't match word #${idx + 1} of your phrase` : undefined}
                    placeholder={`Enter word #${idx + 1}`}
                  />
                </div>
              );
            })}
          </div>

          {savedCheckbox}

          <Button
            type="button"
            disabled={!canProceed}
            onClick={onConfirmed}
            className="h-12 w-full rounded-none text-[15px] font-semibold transition-all"
          >
            Continue
          </Button>

          <button
            type="button"
            onClick={() => setShowChallenge(false)}
            className="w-full text-sm text-neutral-400 hover:underline"
          >
            Go back and view phrase
          </button>
        </CardContent>
      </Card>
    );
  }

  return (
    <Card className="w-full border-0 bg-transparent shadow-none">
      <CardHeader className="flex-col items-start justify-start gap-2.5 border-b-0 min-h-0 px-0 pt-0 pb-6">
        {showSteps && <StepIndicator total={total} current={stageIndex} className="mr-auto" />}
        <CardHeading>
          <CardTitle
            ref={headingRef}
            tabIndex={-1}
            className="text-[26px] leading-tight outline-none"
          >
            Save your recovery phrase
          </CardTitle>
          <CardDescription>
            {recoveryAvailable ? (
              <>Write these {words.length} words down. They&apos;re the only way back in.</>
            ) : (
              <>Write these {words.length} words down and keep them safe</>
            )}
          </CardDescription>
        </CardHeading>
      </CardHeader>
      <CardContent className="space-y-5 px-0 pt-0">
        <p className="text-sm text-neutral-400">
          Write down these words. They will never be shown again.
        </p>

        {recoveryAvailable ? (
          <p className="text-sm text-neutral-400">
            You will need them to recover your account if you forget your password.
          </p>
        ) : (
          /* Recovery is switched off server-side, so promising that this phrase
             gets the account back would be false. Say what is actually true. */
          <div role="status" className="rounded-none border border-amber-800 bg-amber-900/20 p-3">
            <p className="text-xs text-amber-300">{PAUSED_STATUS}</p>
          </div>
        )}

        {/* Numbered word grid — 2 cols on narrow screens so 9-char words
            don't clip at 320px, 3 cols from sm up. */}
        {/* translate="no" and notranslate: a browser's page translation would
            rewrite the words, and the person would write down the wrong ones. */}
        <div
          translate="no"
          data-testid="recovery-phrase-words"
          className="notranslate grid grid-cols-2 gap-2 sm:grid-cols-3"
        >
          {words.map((word, i) => (
            <div
              key={i}
              className="flex items-center gap-2 rounded-none border border-border bg-neutral-800 px-3 py-2"
            >
              <span className="text-xs font-medium text-neutral-500 w-4 text-right">{i + 1}</span>
              <span className="text-sm font-mono text-white">{word}</span>
            </div>
          ))}
        </div>

        <div data-testid="recovery-phrase-actions" className="grid grid-cols-2 gap-2">
          <button type="button" onClick={handleCopy} className={PHRASE_ACTION}>
            <span aria-live="polite">
              {copyState === "copied"
                ? "Copied to clipboard"
                : copyState === "error"
                  ? "Copying didn't work. Select the words manually."
                  : "Copy all words"}
            </span>
          </button>
          <button type="button" onClick={handleDownload} className={PHRASE_ACTION}>
            Download
          </button>
        </div>

        <div className="rounded-none bg-amber-900/20 border border-amber-800 p-3">
          {recoveryAvailable ? (
            <p className="text-xs text-amber-300 font-medium">
              Without this phrase, there is no way to recover your account if you lose your
              password. Ciphera cannot reset your encryption keys.
            </p>
          ) : (
            /* The wrap for this phrase is stored now, so the phrase becomes the
               way back in the moment the ceremony ships. Until then it opens
               nothing — say both halves, or "keep it safe" reads as a promise. */
            <p className="text-xs text-amber-300 font-medium">{PAUSED_KEEP}</p>
          )}
        </div>

        {confirmation === "acknowledge" ? (
          <>
            {savedCheckbox}
            <Button
              type="button"
              disabled={!canProceed}
              onClick={onConfirmed}
              className="h-12 w-full rounded-none text-[15px] font-semibold transition-all"
            >
              Continue
            </Button>
          </>
        ) : (
          <Button
            type="button"
            onClick={() => setShowChallenge(true)}
            className="h-12 w-full rounded-none text-[15px] font-semibold transition-all"
          >
            I wrote it down
          </Button>
        )}
      </CardContent>
    </Card>
  );
}
