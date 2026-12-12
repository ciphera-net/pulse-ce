import { describe, it, expect } from "vitest";
import { readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

/**
 * Copy-honesty guard for RecoveryPhraseDisplay.
 *
 * History: before 11-08-2026 three surfaces each decided for themselves what a
 * recovery phrase could do, and they disagreed — signup called it "the only way
 * back in", the settings tab called it "the only way to regain access", and
 * /recover correctly said recovery was paused. Recovery was fail-closed on the
 * server the whole time, so two of the three were lying.
 *
 * These tests pin the INVARIANT rather than the wording: while recovery is
 * unavailable, nothing in this component may claim the phrase can currently get
 * an account back. They are source-text assertions because the claim lives in
 * copy, and copy is exactly what drifted.
 *
 * This file moved here from id-frontend when the component became part of Facet
 * (03-09-2026). The guard had to come with it: a shared component whose copy is
 * checked in only one of its consumers is a guard that two apps can walk out of.
 * id-frontend keeps a thinner WIRING test asserting its call sites pass their own
 * `recoveryAvailable` in — the two halves together preserve the original
 * invariant.
 *
 * Path resolution uses `fileURLToPath(import.meta.url)`, not `__dirname` —
 * Facet is an ESM package ("type": "module"). See test-css/facet-css.test.ts,
 * the repo's other source-text test, for the same idiom.
 */
const here = dirname(fileURLToPath(import.meta.url));
const SOURCE = join(here, "RecoveryPhraseDisplay.tsx");
const src = readFileSync(SOURCE, "utf8");

/**
 * The source with comments removed.
 *
 * 🔴 This is load-bearing, and it was found by a mutant that stayed green.
 * The gate assertion below originally ran `promise.exec(src)` — which returns
 * only the FIRST match — against the raw source. The component's own docblock
 * explains the rule and, in doing so, quotes the promise it forbids. That
 * comment sits above the JSX, so `exec` matched the COMMENT, found
 * `recoveryAvailable` in the prop docs a few lines above it, and passed. The
 * real JSX was never examined: ungating the actual promise left this test green.
 *
 * The id-frontend test this moved from had the identical `exec` bug and was
 * safe only by luck — no comment there happened to quote a promise. A guard
 * whose correctness depends on nobody documenting it is not a guard.
 *
 * So: strip comments (prose about the rule is not code), and check EVERY
 * occurrence rather than the first.
 */
const code = src
  .replace(/\/\*[\s\S]*?\*\//g, "")
  .split("\n")
  .map((line) => line.replace(/^\s*\/\/.*$/, ""))
  .join("\n");

/**
 * Phrasings that assert the recovery phrase is a working way back into an
 * account, and that this component actually ships. Each must be present AND
 * gated on `recoveryAvailable`.
 *
 * 🔴 Presence is asserted, not assumed. A gate test that iterates matches is
 * vacuous when it finds none — reword the copy and the guard silently stops
 * guarding while staying green. (Found by a mutant that emptied the match list
 * and killed nothing.) Requiring each phrase to exist means a reword must come
 * here and be re-reasoned about, which is the point.
 */
const GATED_PROMISES: Array<[string, RegExp]> = [
  ["the phrase is the way back in", /the only way back in/i],
  // "Without this phrase there is no way to recover your account" is the same
  // promise stated from the other side: it tells the reader that WITH the
  // phrase there is one.
  ["losing the phrase loses the account", /there is no way to recover your account/i],
];

/**
 * Phrasings retired on 11-08-2026 that must never come back in any branch.
 * "the only way to regain access" was the settings tab's wording while
 * /recover simultaneously said recovery was paused — the disagreement that
 * started all of this.
 */
const RETIRED_PROMISES: Array<[string, RegExp]> = [
  ["the settings tab's old wording", /the only way to regain access/i],
];

// While recovery is paused the hand-off has to say all of these. Dropping any
// one turns the panel back into either a promise or a reason to throw the
// phrase away. Owner decision, 03-09-2026.
const PAUSED_TRUTHS: Array<[string, RegExp]> = [
  ["recovery is paused", /recovery is paused/i],
  [
    "the password is currently the only way in",
    /password is\s+currently the only way into your account/i,
  ],
  ["the phrase does nothing yet", /does nothing yet/i],
  ["the phrase is worth keeping", /keep this phrase/i],
  ["the phrase works once recovery returns", /once recovery is switched on/i],
];

describe("RecoveryPhraseDisplay copy honesty", () => {
  it("has a source file to check", () => {
    expect(src.length).toBeGreaterThan(0);
    expect(src).toContain("RecoveryPhraseDisplay");
  });

  it("strips comments without destroying the code it must check", () => {
    // A guard on the guard: if the stripper ever ate the whole file, every
    // assertion below would pass vacuously and report a healthy component.
    expect(code.length).toBeGreaterThan(1000);
    expect(code).toContain("recoveryAvailable ?");
    expect(code).toContain("<CardDescription>");
    // And it really does remove the docblock that caused the original miss.
    expect(src).toContain('"this is the only way back in"');
    expect(code).not.toContain('"this is the only way back in"');
  });

  it("still contains every promise it claims to be guarding", () => {
    // Without this, the gate test below is vacuous the moment the copy is
    // reworded: zero matches iterate zero times and report success.
    for (const [what, promise] of GATED_PROMISES) {
      const hits = [...code.matchAll(new RegExp(promise.source, "gi"))];
      expect(
        hits.length,
        `no longer says ${what} — either restore it or remove it from GATED_PROMISES deliberately`
      ).toBeGreaterThan(0);
    }
  });

  it("gates EVERY promise of recovery on recoveryAvailable", () => {
    // Presence of `recoveryAvailable` somewhere in the file is not enough — the
    // gate has to be on the promise itself. Require it within the JSX branch
    // immediately preceding each promise, so moving a promise out of its
    // conditional fails even though the identifier still appears elsewhere.
    //
    // Every match, not just the first: two copies of a promise where only the
    // first is gated is precisely the drift this exists to catch.
    const LOOKBEHIND = 240;
    let checked = 0;
    for (const [, promise] of GATED_PROMISES) {
      for (const match of code.matchAll(new RegExp(promise.source, "gi"))) {
        const before = code.slice(Math.max(0, match.index - LOOKBEHIND), match.index);
        expect(
          before.includes("recoveryAvailable"),
          `"${match[0]}" (at offset ${match.index}) is not gated on recoveryAvailable — it promises a reset the server refuses`
        ).toBe(true);
        checked++;
      }
    }
    expect(checked, "the gate examined nothing — it cannot have caught anything").toBeGreaterThanOrEqual(
      GATED_PROMISES.length
    );
  });

  it("never revives a retired promise, in any branch", () => {
    for (const [what, promise] of RETIRED_PROMISES) {
      expect(promise.test(code), `${what} is back in the component`).toBe(false);
    }
  });

  it("states that recovery is paused when it is unavailable", () => {
    expect(/paused/i.test(code)).toBe(true);
  });

  it("states all of what is true while recovery is paused", () => {
    for (const [what, pattern] of PAUSED_TRUTHS) {
      expect(
        pattern.test(code),
        `no longer says ${what} — the paused copy must state all ${PAUSED_TRUTHS.length}`
      ).toBe(true);
    }
  });

  it("never tells the user the phrase is what switches recovery back on", () => {
    // The earlier paused copy said "you will need it to switch recovery back
    // on", which reads as a user action. Re-enabling is our work, not theirs.
    expect(code).not.toMatch(/need it to switch recovery back on/i);
  });

  /**
   * 🔴 This assertion is new, and it is the one the id-frontend version could
   * not make. There, `recoveryAvailable` was a module import: every render read
   * the single constant and no caller could get it wrong. As a Facet prop it
   * becomes a value a consumer supplies — so a default here would silently
   * decide policy for any app that forgot to pass it, and the natural default a
   * future editor would reach for is `true`, which renders the promise.
   *
   * Required, undefaulted, and pinned. TypeScript catches an omission at build
   * time only while the consumer is typechecked against this version; this
   * catches the default being ADDED, which typechecking never would.
   */
  it("keeps recoveryAvailable a required prop with no default", () => {
    expect(src).toMatch(/recoveryAvailable:\s*boolean;/);
    expect(src).not.toMatch(/recoveryAvailable\?:/);
    // No default in the destructuring, e.g. `recoveryAvailable = true`.
    expect(src).not.toMatch(/recoveryAvailable\s*=\s*(true|false)/);
  });
});
