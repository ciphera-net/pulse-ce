import { describe, it, expect, vi } from "vitest";
import * as React from "react";
import { render } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { SegmentedControl } from "./SegmentedControl";

const options = [
  { value: "off", label: "Off" },
  { value: "app", label: "In-app" },
  { value: "email", label: "Email" },
];

describe("SegmentedControl", () => {
  it("renders a sharp radiogroup with a neutral (never orange) selected segment", () => {
    const { getByRole, getAllByRole } = render(
      <SegmentedControl options={options} value="app" onChange={() => {}} aria-label="Delivery" />
    );
    const group = getByRole("radiogroup");
    expect(group.className).toContain("rounded-none");
    expect(group.className).toContain("bg-secondary");

    const radios = getAllByRole("radio");
    expect(radios).toHaveLength(3);

    const selected = radios[1]!;
    expect(selected).toHaveAttribute("aria-checked", "true");
    // CRITICAL design rule: selected = accent surface, NEVER brand orange.
    // Since 0.15.0 (alias of Switcher) the surface is the single gliding
    // thumb, not the segment — the rule holds on the thumb.
    const thumb = group.querySelector("[data-facet-switcher-thumb]") as HTMLElement;
    expect(thumb.className).toContain("bg-accent");
    expect(selected.className).toContain("text-foreground");
    expect(selected.className).not.toContain("brand-orange");
    expect(selected.className).not.toContain("bg-primary");
    expect(thumb.className).not.toContain("brand-orange");
  });

  it("uses a roving tabindex — only the selected segment is tabbable", () => {
    const { getAllByRole } = render(
      <SegmentedControl options={options} value="app" onChange={() => {}} aria-label="Delivery" />
    );
    const [off, app, email] = getAllByRole("radio");
    expect(off).toHaveAttribute("tabindex", "-1");
    expect(app).toHaveAttribute("tabindex", "0");
    expect(email).toHaveAttribute("tabindex", "-1");
  });

  it("fires onChange with the clicked segment's value", async () => {
    const onChange = vi.fn();
    const { getByRole } = render(
      <SegmentedControl options={options} value="off" onChange={onChange} aria-label="Delivery" />
    );
    await userEvent.click(getByRole("radio", { name: "Email" }));
    expect(onChange).toHaveBeenCalledWith("email");
  });

  it("moves selection with arrows (wrapping) and follows focus", async () => {
    function Controlled() {
      const [v, setV] = React.useState("off");
      return (
        <SegmentedControl options={options} value={v} onChange={setV} aria-label="Delivery" />
      );
    }
    const { getAllByRole } = render(<Controlled />);
    const [off, app, email] = getAllByRole("radio");

    off!.focus();
    await userEvent.keyboard("{ArrowRight}");
    expect(app).toHaveAttribute("aria-checked", "true");
    expect(app).toHaveFocus();

    await userEvent.keyboard("{ArrowRight}");
    expect(email).toHaveAttribute("aria-checked", "true");

    // wraps forward: last -> first
    await userEvent.keyboard("{ArrowRight}");
    expect(off).toHaveAttribute("aria-checked", "true");

    // wraps backward: first -> last
    await userEvent.keyboard("{ArrowLeft}");
    expect(email).toHaveAttribute("aria-checked", "true");
    expect(email).toHaveFocus();
  });

  it("jumps to the ends with Home/End", async () => {
    function Controlled() {
      const [v, setV] = React.useState("app");
      return (
        <SegmentedControl options={options} value={v} onChange={setV} aria-label="Delivery" />
      );
    }
    const { getAllByRole } = render(<Controlled />);
    const [off, app, email] = getAllByRole("radio");

    app!.focus();
    await userEvent.keyboard("{End}");
    expect(email).toHaveAttribute("aria-checked", "true");
    expect(email).toHaveFocus();

    await userEvent.keyboard("{Home}");
    expect(off).toHaveAttribute("aria-checked", "true");
    expect(off).toHaveFocus();
  });

  it("is inert when disabled — no onChange via click, radios disabled, group aria-disabled", async () => {
    const onChange = vi.fn();
    const { getByRole, getAllByRole } = render(
      <SegmentedControl
        options={options}
        value="off"
        onChange={onChange}
        disabled
        aria-label="Delivery"
      />
    );
    getAllByRole("radio").forEach((r) => expect(r).toBeDisabled());
    await userEvent.click(getByRole("radio", { name: "In-app" }));
    expect(onChange).not.toHaveBeenCalled();
    expect(getByRole("radiogroup")).toHaveAttribute("aria-disabled", "true");
  });

  it("applies the sm size", () => {
    const { getAllByRole } = render(
      <SegmentedControl options={options} value="off" onChange={() => {}} size="sm" aria-label="Delivery" />
    );
    expect(getAllByRole("radio")[0]!.className).toContain("h-7");
  });
});
