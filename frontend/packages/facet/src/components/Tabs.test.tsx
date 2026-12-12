import { describe, it, expect, vi } from "vitest";
import { useState } from "react";
import { render, fireEvent } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { Tabs, type TabItem } from "./Tabs";

const items: TabItem[] = [
  { id: "general", label: "General" },
  { id: "members", label: "Members", badge: 3 },
  { id: "billing", label: "Billing" },
];

describe("Tabs", () => {
  it("renders a labelled tablist of tabs with the active one selected", () => {
    const { getByRole, getAllByRole } = render(
      <Tabs items={items} value="members" onChange={() => {}} aria-label="Workspace" />
    );
    expect(getByRole("tablist")).toHaveAttribute("aria-label", "Workspace");
    const tabs = getAllByRole("tab");
    expect(tabs).toHaveLength(3);

    const active = getByRole("tab", { name: /Members/ });
    expect(active).toHaveAttribute("aria-selected", "true");
    expect(active).toHaveAttribute("tabindex", "0");
    expect(active.className).toContain("text-brand-orange");
    // 2px orange underline is present on the active tab only.
    expect(active.querySelector("span.bg-brand-orange")).not.toBeNull();

    const inactive = getByRole("tab", { name: "General" });
    expect(inactive).toHaveAttribute("aria-selected", "false");
    expect(inactive).toHaveAttribute("tabindex", "-1");
    expect(inactive.className).toContain("text-muted-foreground");
    expect(inactive.querySelector("span.bg-brand-orange")).toBeNull();
  });

  it("renders a badge when provided", () => {
    const { getByText } = render(
      <Tabs items={items} value="general" onChange={() => {}} aria-label="Workspace" />
    );
    expect(getByText("3").className).toContain("rounded-none");
  });

  it("fires onChange when a tab is clicked", async () => {
    const onChange = vi.fn();
    const { getByRole } = render(
      <Tabs items={items} value="general" onChange={onChange} aria-label="Workspace" />
    );
    await userEvent.click(getByRole("tab", { name: "Billing" }));
    expect(onChange).toHaveBeenCalledOnce();
    expect(onChange).toHaveBeenCalledWith("billing");
  });

  it("updates the selected tab when controlled value changes", async () => {
    function Controlled() {
      const [value, setValue] = useState("general");
      return <Tabs items={items} value={value} onChange={setValue} aria-label="Workspace" />;
    }
    const { getByRole } = render(<Controlled />);
    expect(getByRole("tab", { name: "General" })).toHaveAttribute("aria-selected", "true");
    await userEvent.click(getByRole("tab", { name: "Billing" }));
    expect(getByRole("tab", { name: "Billing" })).toHaveAttribute("aria-selected", "true");
    expect(getByRole("tab", { name: "General" })).toHaveAttribute("aria-selected", "false");
  });

  it("moves selection with ArrowRight/ArrowLeft, wrapping at the ends", async () => {
    const onChange = vi.fn();
    const { getByRole } = render(
      <Tabs items={items} value="general" onChange={onChange} aria-label="Workspace" />
    );
    getByRole("tab", { name: "General" }).focus();

    await userEvent.keyboard("{ArrowRight}");
    expect(onChange).toHaveBeenLastCalledWith("members");

    // value is still "general" (uncontrolled mock), so ArrowLeft wraps to the last tab.
    await userEvent.keyboard("{ArrowLeft}");
    expect(onChange).toHaveBeenLastCalledWith("billing");

    await userEvent.keyboard("{End}");
    expect(onChange).toHaveBeenLastCalledWith("billing");
    await userEvent.keyboard("{Home}");
    expect(onChange).toHaveBeenLastCalledWith("general");
  });

  it("skips disabled tabs during keyboard navigation and does not select them", async () => {
    const onChange = vi.fn();
    const withDisabled: TabItem[] = [
      { id: "a", label: "A" },
      { id: "b", label: "B", disabled: true },
      { id: "c", label: "C" },
    ];
    const { getByRole } = render(
      <Tabs items={withDisabled} value="a" onChange={onChange} aria-label="Nav" />
    );

    const disabled = getByRole("tab", { name: "B" });
    expect(disabled).toBeDisabled();

    getByRole("tab", { name: "A" }).focus();
    await userEvent.keyboard("{ArrowRight}");
    expect(onChange).toHaveBeenLastCalledWith("c"); // skipped "b"

    onChange.mockClear();
    await userEvent.click(disabled);
    expect(onChange).not.toHaveBeenCalled();
  });

  it("reveals edge caret buttons only for the side that hides content", () => {
    const { getByRole, queryByLabelText, getByLabelText } = render(
      <Tabs items={items} value="general" onChange={() => {}} aria-label="Workspace" />
    );
    const strip = getByRole("tablist");

    // No overflow → no carets.
    expect(queryByLabelText("Scroll tabs left")).toBeNull();
    expect(queryByLabelText("Scroll tabs right")).toBeNull();

    // Simulate content overflowing to the right (jsdom reports zero layout).
    Object.defineProperty(strip, "clientWidth", { configurable: true, value: 100 });
    Object.defineProperty(strip, "scrollWidth", { configurable: true, value: 500 });
    Object.defineProperty(strip, "scrollLeft", { configurable: true, value: 0, writable: true });
    fireEvent.scroll(strip);
    expect(queryByLabelText("Scroll tabs right")).not.toBeNull();
    expect(queryByLabelText("Scroll tabs left")).toBeNull();

    // Scrolled fully right → left caret, no right caret.
    Object.defineProperty(strip, "scrollLeft", { configurable: true, value: 400, writable: true });
    fireEvent.scroll(strip);
    expect(queryByLabelText("Scroll tabs left")).not.toBeNull();
    expect(queryByLabelText("Scroll tabs right")).toBeNull();

    // Caret nudges the scroll container; carets are out of the roving tab order.
    const scrollBy = vi.fn();
    (strip as unknown as { scrollBy: typeof scrollBy }).scrollBy = scrollBy;
    const leftCaret = getByLabelText("Scroll tabs left");
    expect(leftCaret).toHaveAttribute("tabindex", "-1");
    fireEvent.click(leftCaret);
    expect(scrollBy).toHaveBeenCalledWith({ left: -160, behavior: "smooth" });
  });
});
