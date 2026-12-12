import { describe, it, expect } from "vitest";
import { render } from "@testing-library/react";
import { KeyDerivationProgress } from "./KeyDerivationProgress";

describe("KeyDerivationProgress", () => {
  it("shows the label + hint as a live region with a sharp orange bar", () => {
    const { getByText, getByRole } = render(
      <KeyDerivationProgress label="Deriving vault key" hint="~1.4s" />
    );
    const root = getByRole("status");
    expect(root).toHaveAttribute("aria-live", "polite");
    expect(getByText("Deriving vault key")).toBeInTheDocument();
    expect(getByText("~1.4s")).toBeInTheDocument();
    expect(root.querySelector(".bg-brand-orange")).not.toBeNull();
  });
  it("renders a determinate width when progress is given", () => {
    const { getByRole } = render(<KeyDerivationProgress progress={0.5} />);
    const bar = getByRole("status").querySelector(".bg-brand-orange") as HTMLElement;
    expect(bar.style.width).toBe("50%");
  });

  // The captions name a wait ("Creating your encryption keys", "a few seconds"). They are words,
  // so they are set in the text type at 12 px. Until 0.25.8 they were 10 px mono, which read as a
  // second font on every page that shows the bar.
  it("sets both captions in the text type, never in mono", () => {
    const { getByText } = render(
      <KeyDerivationProgress label="Creating your encryption keys" hint="a few seconds" />
    );
    const label = getByText("Creating your encryption keys");
    const hint = getByText("a few seconds");
    const row = label.parentElement as HTMLElement;
    expect(hint.parentElement).toBe(row);
    for (const el of [row, label, hint]) {
      expect(el.className).not.toMatch(/\bfont-mono\b/);
      expect(el.className).not.toMatch(/text-\[10px\]/);
    }
    expect(row.className).toMatch(/\btext-xs\b/);
    expect(row.className).toMatch(/\btext-muted-foreground\b/);
  });

  it("slides the bar of a wait with no known length, and does not pulse it", () => {
    const { getByRole } = render(<KeyDerivationProgress label="Working" />);
    const bar = getByRole("status").querySelector(".bg-brand-orange") as HTMLElement;
    expect(bar.className).toMatch(/\bfacet-progress-slide\b/);
    expect(bar.className).not.toMatch(/\banimate-pulse\b/);
    expect(bar.style.width).toBe("");
  });

  it("keeps a bar with a known length still: its width is the progress", () => {
    const { getByRole } = render(<KeyDerivationProgress progress={0.25} />);
    const bar = getByRole("status").querySelector(".bg-brand-orange") as HTMLElement;
    expect(bar.className).not.toMatch(/\bfacet-progress-slide\b/);
    expect(bar.style.width).toBe("25%");
  });
});
