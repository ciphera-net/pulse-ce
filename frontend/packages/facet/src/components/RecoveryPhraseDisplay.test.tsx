import { afterEach, beforeEach, describe, it, expect, vi } from "vitest";
import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { RecoveryPhraseDisplay } from "./RecoveryPhraseDisplay";

// A deterministic 12-word phrase. The component picks its 3 challenge words at
// random, so the tests below read the rendered labels ("Word #7") to find out
// which ones it picked rather than assuming — the same reason the word COUNT is
// derived from the phrase instead of hardcoded.
const TWELVE = "alpha bravo charlie delta echo foxtrot golf hotel india juliet kilo lima";
const TWENTY_FOUR = `${TWELVE} mike november oscar papa quebec romeo sierra tango uniform victor whiskey xray`;

/** Read back which word indices the challenge asked for, from its labels. */
function challengeIndices(): number[] {
  return screen
    .getAllByText(/^Word #\d+$/)
    .map((el) => Number(el.textContent!.replace("Word #", "")) - 1);
}

function renderDisplay(props: Partial<React.ComponentProps<typeof RecoveryPhraseDisplay>> = {}) {
  return render(
    <RecoveryPhraseDisplay
      phrase={TWELVE}
      onConfirmed={() => {}}
      recoveryAvailable={false}
      {...props}
    />
  );
}

describe("RecoveryPhraseDisplay", () => {
  it("marks the word grid as never machine translated", () => {
    renderDisplay({ phrase: TWENTY_FOUR });
    const grid = screen.getByTestId("recovery-phrase-words");
    expect(grid).toHaveAttribute("translate", "no");
    expect(grid).toHaveClass("notranslate");
    // Every word sits inside the marked element.
    for (const w of TWENTY_FOUR.split(" ")) expect(grid).toContainElement(screen.getByText(w));
  });

  it("derives the word count from the phrase rather than hardcoding it", () => {
    const { unmount } = renderDisplay();
    expect(screen.getByText("alpha")).toBeInTheDocument();
    expect(screen.getByText("lima")).toBeInTheDocument();
    expect(screen.getByText(/Write these 12 words down/)).toBeInTheDocument();
    unmount();

    renderDisplay({ phrase: TWENTY_FOUR });
    expect(screen.getByText(/Write these 24 words down/)).toBeInTheDocument();
    expect(screen.getByText("xray")).toBeInTheDocument();
  });

  it("numbers every word", () => {
    renderDisplay();
    for (let i = 1; i <= 12; i++) {
      expect(screen.getByText(String(i))).toBeInTheDocument();
    }
  });

  it("omits the step indicator unless both stageIndex and total are given", () => {
    const { container, unmount } = renderDisplay({ stageIndex: 1 });
    expect(container.querySelectorAll("[data-slot='card-header'] > *").length).toBe(1);
    unmount();
    // With both, a second child (the indicator) appears ahead of the heading.
    const { container: withSteps } = renderDisplay({ stageIndex: 1, total: 4 });
    expect(withSteps.querySelectorAll("[data-slot='card-header'] > *").length).toBe(2);
  });

  describe("when recovery is AVAILABLE", () => {
    it("says the phrase is the way back in", () => {
      renderDisplay({ recoveryAvailable: true });
      expect(screen.getByText(/the only way back in/)).toBeInTheDocument();
      expect(
        screen.getByText("Write these 12 words down. They're the only way back in.")
      ).toBeInTheDocument();
      expect(document.body.textContent ?? "").not.toMatch(/[\u2013\u2014]/);
      expect(screen.getByText(/there is no way to recover your account/)).toBeInTheDocument();
    });

    it("does not claim recovery is paused", () => {
      renderDisplay({ recoveryAvailable: true });
      expect(screen.queryByText(/recovery is paused/i)).not.toBeInTheDocument();
      expect(screen.queryByText(/does nothing yet/i)).not.toBeInTheDocument();
    });
  });

  describe("when recovery is UNAVAILABLE", () => {
    it("makes no claim the phrase can currently get the account back", () => {
      renderDisplay({ recoveryAvailable: false });
      expect(screen.queryByText(/the only way back in/)).not.toBeInTheDocument();
      expect(screen.queryByText(/there is no way to recover your account/)).not.toBeInTheDocument();
      expect(
        screen.queryByText(/You will need them to recover your account/)
      ).not.toBeInTheDocument();
    });

    it("states that recovery is paused and the password is the only way in", () => {
      renderDisplay({ recoveryAvailable: false });
      expect(screen.getByText(/Account recovery is paused/)).toBeInTheDocument();
      expect(
        screen.getByText(/password is\s+currently the only way into your account/)
      ).toBeInTheDocument();
    });

    it("still tells the user to keep the phrase, and why", () => {
      renderDisplay({ recoveryAvailable: false });
      const keep = screen.getByText(/Keep this phrase anyway/);
      expect(keep).toBeInTheDocument();
      expect(keep.textContent).toMatch(/does nothing yet/);
      expect(keep.textContent).toMatch(/once recovery is switched on/);
    });
  });

  describe("the confirmation challenge", () => {
    it("asks for exactly 3 words, and only after the user says they wrote it down", async () => {
      renderDisplay();
      expect(screen.queryByText(/^Word #\d+$/)).not.toBeInTheDocument();
      await userEvent.click(screen.getByRole("button", { name: "I wrote it down" }));
      expect(challengeIndices().length).toBe(3);
    });

    it("keeps Continue disabled until all 3 words match AND the box is ticked", async () => {
      const onConfirmed = vi.fn();
      renderDisplay({ onConfirmed });
      await userEvent.click(screen.getByRole("button", { name: "I wrote it down" }));

      const words = TWELVE.split(" ");
      const indices = challengeIndices();
      const cont = screen.getByRole("button", { name: "Continue" });
      expect(cont).toBeDisabled();

      const boxes = screen.getAllByPlaceholderText(/^Enter word #\d+$/);
      for (let i = 0; i < indices.length; i++) {
        await userEvent.type(boxes[i]!, words[indices[i]!]!);
      }
      // All correct, but the "I have saved it" box is still unticked.
      expect(cont).toBeDisabled();

      await userEvent.click(screen.getByRole("checkbox"));
      expect(cont).toBeEnabled();
      await userEvent.click(cont);
      expect(onConfirmed).toHaveBeenCalledOnce();
    });

    it("accepts a correct word regardless of case and surrounding space", async () => {
      renderDisplay();
      await userEvent.click(screen.getByRole("button", { name: "I wrote it down" }));
      const words = TWELVE.split(" ");
      const indices = challengeIndices();
      const boxes = screen.getAllByPlaceholderText(/^Enter word #\d+$/);
      for (let i = 0; i < indices.length; i++) {
        await userEvent.type(boxes[i]!, `  ${words[indices[i]!]!.toUpperCase()}  `);
      }
      await userEvent.click(screen.getByRole("checkbox"));
      expect(screen.getByRole("button", { name: "Continue" })).toBeEnabled();
    });

    it("reports a mismatch only after the field is left, never mid-word", async () => {
      renderDisplay();
      await userEvent.click(screen.getByRole("button", { name: "I wrote it down" }));
      const boxes = screen.getAllByPlaceholderText(/^Enter word #\d+$/);
      await userEvent.type(boxes[0]!, "wrongword");
      // Still focused — no error yet.
      expect(screen.queryByText(/Doesn't match word/)).not.toBeInTheDocument();
      await userEvent.tab();
      expect(screen.getByText(/Doesn't match word/)).toBeInTheDocument();
    });

    it("can go back to the phrase without losing it", async () => {
      renderDisplay();
      await userEvent.click(screen.getByRole("button", { name: "I wrote it down" }));
      await userEvent.click(screen.getByRole("button", { name: "Go back and view phrase" }));
      expect(screen.getByText("alpha")).toBeInTheDocument();
    });
  });

  describe("acknowledge confirmation", () => {
    it("never shows the retype challenge", async () => {
      renderDisplay({ confirmation: "acknowledge" });
      expect(screen.queryByRole("button", { name: "I wrote it down" })).not.toBeInTheDocument();
      expect(screen.queryByText(/^Word #\d+$/)).not.toBeInTheDocument();
      // The phrase and the confirmation live on the same screen.
      expect(screen.getByText("alpha")).toBeInTheDocument();
      expect(screen.getByRole("checkbox")).toBeInTheDocument();
    });

    it("keeps Continue disabled until the box is ticked, then confirms", async () => {
      const onConfirmed = vi.fn();
      renderDisplay({ confirmation: "acknowledge", onConfirmed });
      const cont = screen.getByRole("button", { name: "Continue" });
      expect(cont).toBeDisabled();
      await userEvent.click(cont);
      expect(onConfirmed).not.toHaveBeenCalled();

      await userEvent.click(screen.getByRole("checkbox"));
      expect(cont).toBeEnabled();
      await userEvent.click(cont);
      expect(onConfirmed).toHaveBeenCalledOnce();
    });

    it("defaults to the retype challenge when the prop is omitted", () => {
      renderDisplay();
      expect(screen.getByRole("button", { name: "I wrote it down" })).toBeInTheDocument();
      expect(screen.queryByRole("checkbox")).not.toBeInTheDocument();
    });
  });

  describe("copying", () => {
    it("copies the whole phrase and says so", async () => {
      const writeText = vi.fn().mockResolvedValue(undefined);
      Object.assign(navigator, { clipboard: { writeText } });
      renderDisplay();
      await userEvent.click(screen.getByRole("button", { name: /Copy all words/ }));
      expect(writeText).toHaveBeenCalledWith(TWELVE);
      expect(await screen.findByText("Copied to clipboard")).toBeInTheDocument();
    });

    it("surfaces a clipboard failure instead of silently doing nothing", async () => {
      const writeText = vi.fn().mockRejectedValue(new Error("denied"));
      Object.assign(navigator, { clipboard: { writeText } });
      renderDisplay();
      await userEvent.click(screen.getByRole("button", { name: /Copy all words/ }));
      expect(
        await screen.findByText("Copying didn't work. Select the words manually.")
      ).toBeInTheDocument();
      // The words stay on screen as the manual fallback.
      expect(document.body.textContent ?? "").not.toMatch(/[\u2013\u2014]/);
      expect(screen.getByText("alpha")).toBeInTheDocument();
    });
  });

  describe("downloading", () => {
    // jsdom makes no object URLs and saves no files, so the test stands in for
    // both and keeps what the browser would have saved.
    let saved: { blobs: Blob[]; names: string[]; hrefs: string[]; revoked: string[] };
    let restore: () => void;

    beforeEach(() => {
      saved = { blobs: [], names: [], hrefs: [], revoked: [] };
      const create = URL.createObjectURL;
      const revoke = URL.revokeObjectURL;
      URL.createObjectURL = (blob: Blob) => {
        saved.blobs.push(blob);
        return `blob:phrase-${saved.blobs.length}`;
      };
      URL.revokeObjectURL = (url: string) => void saved.revoked.push(url);
      const click = vi
        .spyOn(HTMLAnchorElement.prototype, "click")
        .mockImplementation(function (this: HTMLAnchorElement) {
          saved.names.push(this.download);
          saved.hrefs.push(this.getAttribute("href") ?? "");
        });
      vi.stubGlobal("fetch", vi.fn());
      restore = () => {
        URL.createObjectURL = create;
        URL.revokeObjectURL = revoke;
        click.mockRestore();
        vi.unstubAllGlobals();
      };
    });

    afterEach(() => restore());

    const readText = (blob: Blob) =>
      new Promise<string>((resolve, reject) => {
        const reader = new FileReader();
        reader.onload = () => resolve(String(reader.result));
        reader.onerror = () => reject(reader.error);
        reader.readAsText(blob);
      });

    /** The file for a phrase, line by line: everything but the line under the title is fixed. */
    const fileFor = (phrase: string, line: string) =>
      [
        "Ciphera recovery phrase",
        "",
        line,
        "",
        ...phrase.split(" ").map((word, i) => `${i + 1}. ${word}`),
        "",
        "You can paste this line where Ciphera asks for your recovery phrase:",
        phrase,
        "",
      ].join("\n");

    it("sits beside Copy all words as its equal, in both confirmation modes", () => {
      for (const confirmation of ["retype", "acknowledge"] as const) {
        const { unmount } = renderDisplay({ confirmation });
        const copy = screen.getByRole("button", { name: "Copy all words" });
        const download = screen.getByRole("button", { name: "Download" });
        const pair = screen.getByTestId("recovery-phrase-actions");
        expect([...pair.children]).toEqual([copy, download]);
        expect(pair).toHaveClass("grid", "grid-cols-2", "gap-2");
        expect(download.className).toBe(copy.className);
        unmount();
      }
    });

    it("saves ciphera-recovery-phrase.txt: the title, the line, the numbered words and the line to paste", async () => {
      renderDisplay({ phrase: TWENTY_FOUR, recoveryAvailable: true, confirmation: "acknowledge" });
      await userEvent.click(screen.getByRole("button", { name: "Download" }));

      expect(saved.names).toEqual(["ciphera-recovery-phrase.txt"]);
      expect(saved.blobs).toHaveLength(1);
      expect(saved.blobs[0]!.type).toBe("text/plain");
      expect(await readText(saved.blobs[0]!)).toBe(
        fileFor(
          TWENTY_FOUR,
          "These 24 words are the only way back into your Ciphera account if you forget your password. Keep them where only you can open them, such as a password manager."
        )
      );
      // The link opened the file it was given, and the object URL is let go after.
      expect(saved.hrefs).toEqual(["blob:phrase-1"]);
      expect(saved.revoked).toEqual(["blob:phrase-1"]);
      // Made in the browser: nothing is sent anywhere.
      expect(fetch).not.toHaveBeenCalled();
    });

    it("while recovery is paused, the file says what the panel says", async () => {
      renderDisplay({ recoveryAvailable: false, confirmation: "acknowledge" });
      await userEvent.click(screen.getByRole("button", { name: "Download" }));

      const status = screen.getByText(/Account recovery is paused/).textContent;
      const keep = screen.getByText(/Keep this phrase anyway/).textContent;
      const text = await readText(saved.blobs[0]!);
      expect(text).toBe(fileFor(TWELVE, `${status} ${keep}`));
      expect(text.split("\n")[2]).toMatch(
        /^Account recovery is paused while we finish a security improvement\. .* Ciphera cannot reset your encryption keys\.$/
      );
      expect(text).not.toMatch(/only way back/i);
    });
  });
});
