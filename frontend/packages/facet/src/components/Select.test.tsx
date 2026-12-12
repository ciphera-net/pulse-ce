import { describe, it, expect, vi, beforeAll } from "vitest";
import { render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { readFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { Select, type SelectOption, type SelectOptionGroup } from "./Select";

// Radix Select drives its listbox with pointer capture, scrollIntoView, and a
// ResizeObserver-backed popper — none of which jsdom implements. Polyfill them
// so the component behaves as it would in a real browser.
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

const options: SelectOption[] = [
  { value: "us", label: "United States" },
  { value: "ca", label: "Canada" },
  { value: "mx", label: "Mexico", description: "North America" },
];

const groups: SelectOptionGroup[] = [
  { label: "Europe", options: [{ value: "Europe/Brussels", label: "Europe/Brussels" }] },
  {
    label: "Asia",
    options: [
      { value: "Asia/Karachi", label: "Asia/Karachi" },
      { value: "Asia/Tokyo", label: "Asia/Tokyo" },
    ],
  },
];

describe("Select", () => {
  it("renders a sharp, input-like combobox trigger showing the placeholder", () => {
    render(<Select options={options} placeholder="Pick a country" onChange={() => {}} />);
    const trigger = screen.getByRole("combobox");
    expect(trigger.className).toContain("rounded-none");
    expect(trigger.className).toContain("border-input");
    expect(trigger.className).toContain("h-11");
    expect(trigger.className).not.toContain("shadow");
    expect(screen.getByText("Pick a country")).toBeInTheDocument();
  });

  it("uses the house motion curve on the trigger's color transition", () => {
    render(<Select options={options} placeholder="Pick" onChange={() => {}} />);
    const trigger = screen.getByRole("combobox");
    expect(trigger.className).toContain("duration-fast");
    expect(trigger.className).toContain("ease-apple");
    expect(trigger.className).not.toContain("duration-200");
    expect(trigger.className).not.toContain("ease-in-out");
  });

  it("reflects the controlled value in the trigger", () => {
    render(<Select options={options} value="ca" onChange={() => {}} />);
    expect(screen.getByRole("combobox")).toHaveTextContent("Canada");
  });

  it("opens on click and fires onChange with the chosen option value", async () => {
    const user = userEvent.setup();
    const onChange = vi.fn();
    render(<Select options={options} placeholder="Pick" onChange={onChange} />);

    await user.click(screen.getByRole("combobox"));
    expect(screen.getByRole("listbox")).toBeInTheDocument();
    expect(screen.getAllByRole("option")).toHaveLength(3);

    await user.click(screen.getByRole("option", { name: /Mexico/ }));
    expect(onChange).toHaveBeenCalledOnce();
    expect(onChange).toHaveBeenCalledWith("mx");
  });

  it("opens and selects with the keyboard (open + typeahead + Enter)", async () => {
    const user = userEvent.setup();
    const onChange = vi.fn();
    render(<Select options={options} placeholder="Pick" onChange={onChange} />);

    const trigger = screen.getByRole("combobox");
    trigger.focus();
    await user.keyboard("{Enter}"); // open the listbox
    expect(screen.getByRole("listbox")).toBeInTheDocument();

    await user.keyboard("c"); // typeahead → Canada
    await user.keyboard("{Enter}"); // commit highlighted option
    expect(onChange).toHaveBeenCalledWith("ca");
  });

  it("does not open or fire onChange when disabled", async () => {
    const user = userEvent.setup();
    const onChange = vi.fn();
    render(<Select options={options} placeholder="Pick" disabled onChange={onChange} />);

    const trigger = screen.getByRole("combobox");
    expect(trigger).toBeDisabled();
    await user.click(trigger);
    expect(screen.queryByRole("listbox")).not.toBeInTheDocument();
    expect(onChange).not.toHaveBeenCalled();
  });

  it("renders the error message, marks the trigger invalid, and links it via aria-describedby", () => {
    render(<Select options={options} error="Selection required" onChange={() => {}} />);
    const trigger = screen.getByRole("combobox");
    expect(trigger).toHaveAttribute("aria-invalid", "true");
    expect(trigger.className).toContain("border-destructive");

    const message = screen.getByText("Selection required");
    expect(message).toHaveClass("text-destructive");
    expect(trigger.getAttribute("aria-describedby")).toBe(message.getAttribute("id"));
  });

  it("applies the compact size", () => {
    render(<Select options={options} size="sm" placeholder="Pick" onChange={() => {}} />);
    expect(screen.getByRole("combobox").className).toContain("h-9");
  });

  it("opens the listbox on click and removes it again once dismissed", async () => {
    const user = userEvent.setup();
    render(<Select options={options} placeholder="Pick" onChange={() => {}} />);

    await user.click(screen.getByRole("combobox"));
    expect(screen.getByRole("listbox")).toBeInTheDocument();

    // Escape drives Radix's own dismiss path (context.onOpenChange(false)),
    // which now flows through our controlled `open` state into AnimatePresence
    // — real framer-motion plays the exit here, so give it real time rather
    // than asserting synchronously.
    await user.keyboard("{Escape}");
    await waitFor(() => {
      expect(screen.queryByRole("listbox")).not.toBeInTheDocument();
    });
  });

  // The listbox's open/close motion is driven by real inline styles that
  // framer-motion writes across animation frames — a value jsdom cannot read
  // reliably at an arbitrary point in a real-time transition. Rather than race
  // it, this checks the wiring the same way RecoveryPhraseDisplay.honesty.test.ts
  // checks a copy invariant: read the component's own source.
  it("wires the listbox open/close motion to AnimatePresence and the house tokens", () => {
    const here = dirname(fileURLToPath(import.meta.url));
    const src = readFileSync(join(here, "Select.tsx"), "utf8");

    const framerImport = src.match(/import\s*\{([^}]*)\}\s*from\s*["']framer-motion["']/);
    expect(framerImport).not.toBeNull();
    expect(framerImport![1]).toMatch(/\bmotion\b/);
    expect(framerImport![1]).toMatch(/\bAnimatePresence\b/);

    const motionTokenImport = src.match(/import\s*\{([^}]*)\}\s*from\s*["']\.\.\/motion["']/);
    expect(motionTokenImport).not.toBeNull();
    expect(motionTokenImport![1]).toMatch(/\bDURATION_FAST\b/);
    expect(motionTokenImport![1]).toMatch(/\bEASE_APPLE\b/);

    expect(src).toMatch(/<AnimatePresence>/);
    expect(src).toMatch(/<motion\.div/);
  });
  // Reduced motion: the menu still opens and closes, but on a zero-duration
  // transition. jsdom cannot observe the tween, so this pins the wiring the way
  // the motion guard above does (useReducedMotion consulted, duration 0 fallback).
  it("honours prefers-reduced-motion by collapsing the menu transition to zero", () => {
    const here = dirname(fileURLToPath(import.meta.url));
    const src = readFileSync(join(here, "Select.tsx"), "utf8");
    expect(src).toMatch(/useReducedMotion\(\)/);
    expect(src).toMatch(/reducedMotion\s*\?\s*\{\s*duration:\s*0\s*\}/);
  });


  // ── Option groups (0.20.0) ────────────────────────────────────────────────
  // Built for Pulse's site-timezone picker: a list long enough that a reader
  // needs landmarks. A heading must organise the list without becoming part of
  // it — not selectable, not a value, not a stop for the keyboard.
  it("renders each group heading once, above its own options", async () => {
    const user = userEvent.setup();
    render(<Select groups={groups} placeholder="Pick" onChange={() => {}} />);
    await user.click(screen.getByRole("combobox"));

    await waitFor(() => expect(screen.getByRole("listbox")).toBeInTheDocument());
    for (const g of groups) expect(screen.getAllByText(g.label)).toHaveLength(1);

    // Every option is present, and the headings are not among them.
    const optionLabels = screen.getAllByRole("option").map((o) => o.textContent);
    expect(optionLabels).toHaveLength(3);
    expect(optionLabels.join(" ")).toContain("Asia/Karachi");
    expect(optionLabels.some((t) => t === "Europe" || t === "Asia")).toBe(false);
  });

  it("selects from inside a group and reports the option's value", async () => {
    const onChange = vi.fn();
    const user = userEvent.setup();
    render(<Select groups={groups} placeholder="Pick" onChange={onChange} />);

    await user.click(screen.getByRole("combobox"));
    await user.click(await screen.findByRole("option", { name: "Asia/Karachi" }));
    expect(onChange).toHaveBeenCalledWith("Asia/Karachi");
  });

  it("shows a grouped value in the trigger, so the caller need not flatten the list", () => {
    render(<Select groups={groups} value="Asia/Tokyo" onChange={() => {}} />);
    expect(screen.getByRole("combobox")).toHaveTextContent("Asia/Tokyo");
  });

  it("draws an option's detail beside its label in the list, and keeps it out of the trigger and typeahead", async () => {
    const user = userEvent.setup();
    const onChange = vi.fn();
    const people: SelectOption[] = [
      { value: "a", label: "Maren Lindqvist", detail: "maren@example.com", description: "Admin" },
      { value: "b", label: "Jonas Weber", detail: "jonas@example.com" },
    ];
    render(<Select options={people} value="a" onChange={onChange} />);
    const trigger = screen.getByRole("combobox");
    expect(trigger).toHaveTextContent("Maren Lindqvist");
    expect(trigger).not.toHaveTextContent("maren@example.com");

    await user.click(trigger);
    const maren = await screen.findByRole("option", { name: /Maren Lindqvist/ });
    const detail = within(maren).getByText("maren@example.com");
    expect(detail).toHaveClass("text-muted-foreground", "truncate");
    // On the label's line, with the description still a line of its own under it.
    expect(detail.parentElement).toContainElement(within(maren).getByText("Maren Lindqvist"));
    expect(detail.parentElement).not.toContainElement(within(maren).getByText("Admin"));

    await user.keyboard("j"); // typeahead reads the label, not the detail
    await user.keyboard("{Enter}");
    expect(onChange).toHaveBeenCalledWith("b");
  });

  it("draws an option without a detail exactly as before", async () => {
    const user = userEvent.setup();
    render(<Select options={options} placeholder="Pick" onChange={() => {}} />);
    await user.click(screen.getByRole("combobox"));
    const mexico = await screen.findByRole("option", { name: /Mexico/ });
    const label = within(mexico).getByText("Mexico");
    expect(label.parentElement).toHaveClass("flex-col");
  });

  it("leaves the flat list untouched — options still render with no groups given", async () => {
    const user = userEvent.setup();
    render(<Select options={options} placeholder="Pick" onChange={() => {}} />);
    await user.click(screen.getByRole("combobox"));
    expect(await screen.findAllByRole("option")).toHaveLength(options.length);
    expect(screen.queryByText("Europe")).toBeNull();
  });
});
