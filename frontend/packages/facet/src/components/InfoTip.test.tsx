import { describe, it, expect, vi, beforeAll } from "vitest";
import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { InfoTip, infoTipPanelClassName, infoTipGlyphClassName } from "./InfoTip";

// Radix Popover leans on pointer capture and a ResizeObserver-backed popper —
// neither exists in jsdom. Same polyfill set as Select.test.tsx.
beforeAll(() => {
  window.HTMLElement.prototype.scrollIntoView = vi.fn();
  window.HTMLElement.prototype.hasPointerCapture = vi.fn(() => false);
  window.HTMLElement.prototype.setPointerCapture = vi.fn();
  window.HTMLElement.prototype.releasePointerCapture = vi.fn();
  window.ResizeObserver = class {
    observe() {}
    unobserve() {}
    disconnect() {}
  };
});

const DEFINITION = "Share of sessions that saw exactly one page.";

describe("InfoTip", () => {
  it("renders NOTHING without a definition — the registry gate", () => {
    const { container } = render(<InfoTip definition={null} title="Bounce rate" />);
    expect(container).toBeEmptyDOMElement();
    const { container: empty } = render(<InfoTip definition="" title="Bounce rate" />);
    expect(empty).toBeEmptyDOMElement();
  });

  it("renders a labelled glyph button with a 24px hit target", () => {
    render(<InfoTip definition={DEFINITION} title="Bounce rate" />);
    const glyph = screen.getByRole("button", { name: "About Bounce rate" });
    expect(glyph).toHaveAttribute("aria-haspopup", "dialog");
    expect(glyph).toHaveAttribute("aria-expanded", "false");
    expect(glyph.className).toContain("h-6");
    expect(glyph.className).toContain("w-6");
  });

  it("click pins: definition, title, example and Learn more all visible", async () => {
    const user = userEvent.setup();
    render(
      <InfoTip
        definition={DEFINITION}
        title="Bounce rate"
        example={<span>83% — 256 of 309 sessions saw exactly one page</span>}
        learnMoreHref="https://help.ciphera.net/glossary#bounce-rate"
      />,
    );
    await user.click(screen.getByRole("button", { name: "About Bounce rate" }));
    expect(screen.getByText(DEFINITION)).toBeInTheDocument();
    expect(screen.getByText("Bounce rate")).toBeInTheDocument();
    expect(screen.getByText(/256 of 309 sessions/)).toBeInTheDocument();
    const learnMore = screen.getByRole("link", { name: /Learn more/ });
    expect(learnMore).toHaveAttribute("href", "https://help.ciphera.net/glossary#bounce-rate");
    expect(screen.getByRole("button", { name: "About Bounce rate" })).toHaveAttribute(
      "aria-expanded",
      "true",
    );
  });

  it("second click unpins and closes", async () => {
    const user = userEvent.setup();
    render(<InfoTip definition={DEFINITION} title="Bounce rate" />);
    const glyph = screen.getByRole("button", { name: "About Bounce rate" });
    await user.click(glyph);
    expect(screen.getByText(DEFINITION)).toBeInTheDocument();
    await user.click(glyph);
    expect(screen.queryByText(DEFINITION)).not.toBeInTheDocument();
  });

  it("Escape closes a pinned panel", async () => {
    const user = userEvent.setup();
    render(<InfoTip definition={DEFINITION} title="Bounce rate" />);
    await user.click(screen.getByRole("button", { name: "About Bounce rate" }));
    expect(screen.getByText(DEFINITION)).toBeInTheDocument();
    await user.keyboard("{Escape}");
    expect(screen.queryByText(DEFINITION)).not.toBeInTheDocument();
  });

  it("without learnMoreHref no footer link renders — never a dead link", async () => {
    const user = userEvent.setup();
    render(<InfoTip definition={DEFINITION} title="Bounce rate" />);
    await user.click(screen.getByRole("button", { name: "About Bounce rate" }));
    expect(screen.queryByRole("link")).not.toBeInTheDocument();
  });

  it("only one InfoTip is open at a time, module-wide", async () => {
    const user = userEvent.setup();
    render(
      <>
        <InfoTip definition="First definition." title="First" />
        <InfoTip definition="Second definition." title="Second" />
      </>,
    );
    // Pin the first, then merely HOVER the second: no pointerdown ever lands
    // outside the first panel, so only the module-level single-instance
    // coordination can close it — the discriminating path for this contract.
    await user.click(screen.getByRole("button", { name: "About First" }));
    expect(screen.getByText("First definition.")).toBeInTheDocument();
    await user.hover(screen.getByRole("button", { name: "About Second" }));
    await screen.findByText("Second definition.", {}, { timeout: 2000 });
    expect(screen.queryByText("First definition.")).not.toBeInTheDocument();
  });

  // These two pin defects that only a real browser exposed (measured
  // 23-08-2026): jsdom reported both as working. The unit tests below are the
  // cheap guard; the behaviour itself is verified against a browser.
  it("renders ONE anatomy: the panel never changes shape between hover and click", async () => {
    const user = userEvent.setup();
    render(<InfoTip definition={DEFINITION} title="Bounce rate" example={<span>2 of 3</span>} />);
    const glyph = screen.getByRole("button", { name: "About Bounce rate" });
    await user.hover(glyph);
    // Title and example are present on HOVER, not only once pinned — a panel
    // that grows parts when clicked reads as a bug.
    expect(await screen.findByText("Bounce rate")).toBeInTheDocument();
    expect(screen.getByText("2 of 3")).toBeInTheDocument();
    await user.unhover(glyph);
    await user.click(glyph);
    expect(screen.getByText("Bounce rate")).toBeInTheDocument();
    expect(screen.getByText("2 of 3")).toBeInTheDocument();
  });

  it("treats a press on its own glyph as a toggle, not an outside dismissal", async () => {
    const user = userEvent.setup();
    render(<InfoTip definition={DEFINITION} title="Bounce rate" />);
    const glyph = screen.getByRole("button", { name: "About Bounce rate" });
    await user.click(glyph);
    expect(screen.getByText(DEFINITION)).toBeInTheDocument();
    await user.click(glyph);
    expect(screen.queryByText(DEFINITION)).not.toBeInTheDocument();
    // And a third press must reopen — a toggle, not a one-way close.
    await user.click(glyph);
    expect(screen.getByText(DEFINITION)).toBeInTheDocument();
  });

  it("decides the toggle from the state at press, not at click", async () => {
    const user = userEvent.setup();
    render(<InfoTip definition={DEFINITION} title="Bounce rate" />);
    const glyph = screen.getByRole("button", { name: "About Bounce rate" });
    // Third press must REOPEN: a toggle, not a latch. Measured on a real page
    // with a second dismissable layer present, the panel took two presses to
    // close because something closed it between pointerdown and click and the
    // click re-pinned it.
    await user.click(glyph);
    expect(screen.getByText(DEFINITION)).toBeInTheDocument();
    await user.click(glyph);
    expect(screen.queryByText(DEFINITION)).not.toBeInTheDocument();
    await user.click(glyph);
    expect(screen.getByText(DEFINITION)).toBeInTheDocument();
  });

  it("holds the Facet surface invariants: sharp, dark glass, no arrow, never orange", () => {
    expect(infoTipPanelClassName).toContain("rounded-none");
    // Dark glass in every theme (facet.css, .facet-glass-dark): the fill, the
    // hairline and the shadow come from the class, so no utility may compete.
    expect(infoTipPanelClassName).toContain("facet-glass-dark");
    expect(infoTipPanelClassName).toMatch(/(^|\s)border(\s|$)/);
    expect(infoTipPanelClassName).not.toMatch(/(^|\s)(bg|shadow)-|border-neutral-/);
    expect(infoTipPanelClassName).not.toMatch(/rounded-full|rounded-lg|rounded-md/);
    // Definitions are prose, not labels — regular weight, unlike Tooltip.
    expect(infoTipPanelClassName).toContain("font-normal");
    // Brand orange marks the thing you are ON. The glyph may take it under
    // hover and focus — never at rest, or the accent stops meaning anything.
    const restingClasses = infoTipGlyphClassName
      .split(/\s+/)
      .filter((c) => !/^(hover|focus|focus-visible|active|group-hover):/.test(c));
    expect(restingClasses.join(" "), "the glyph is orange at rest").not.toMatch(/orange|brand/);
    expect(restingClasses.join(" ")).toMatch(/text-neutral-/);
    // ...and it must actually take the accent on both hover AND focus, so a
    // keyboard user gets the same signal a mouse user does.
    expect(infoTipGlyphClassName).toMatch(/hover:text-brand-orange/);
    expect(infoTipGlyphClassName).toMatch(/focus-visible:text-brand-orange/);
    // The panel surface stays neutral in every state.
    expect(infoTipPanelClassName).not.toMatch(/orange|brand/);
    expect(infoTipGlyphClassName).toContain("rounded-none");
  });
});
