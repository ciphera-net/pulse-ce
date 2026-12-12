import { describe, it, expect, vi } from "vitest";
import * as React from "react";
import { render } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { Checkbox } from "./Checkbox";

describe("Checkbox", () => {
  it("renders a sharp, transparent checkbox that reflects checked", () => {
    const { getByRole, rerender } = render(<Checkbox checked={false} onChange={() => {}} />);
    const box = getByRole("checkbox");
    expect(box).toHaveAttribute("aria-checked", "false");
    expect(box.className).toContain("rounded-none");
    expect(box.className).toContain("border-input");
    expect(box.className).toContain("bg-transparent");
    // No mark when unchecked.
    expect(box.querySelector("svg")).toBeNull();

    rerender(<Checkbox checked onChange={() => {}} />);
    expect(box).toHaveAttribute("aria-checked", "true");
    // Checked = control-state accent (bg-primary), same as Toggle-on.
    expect(box.className).toContain("bg-primary");
    expect(box.className).toContain("border-primary");
    expect(box.querySelector("svg")).not.toBeNull();
  });

  it("uses the house motion curve for the box's color transition", () => {
    const { getByRole } = render(<Checkbox checked={false} onChange={() => {}} />);
    const box = getByRole("checkbox");
    expect(box.className).toContain("duration-fast");
    expect(box.className).toContain("ease-apple");
    expect(box.className).not.toContain("duration-200");
    expect(box.className).not.toContain("ease-in-out");
  });

  it("fires onChange on click", async () => {
    const onChange = vi.fn();
    const { getByRole } = render(<Checkbox checked={false} onChange={onChange} />);
    await userEvent.click(getByRole("checkbox"));
    expect(onChange).toHaveBeenCalledOnce();
  });

  it("drives a controlled parent across clicks", async () => {
    function Controlled() {
      const [on, setOn] = React.useState(false);
      return <Checkbox checked={on} onChange={() => setOn((v) => !v)} />;
    }
    const { getByRole } = render(<Controlled />);
    const ctl = getByRole("checkbox");
    expect(ctl).toHaveAttribute("aria-checked", "false");
    await userEvent.click(ctl);
    expect(ctl).toHaveAttribute("aria-checked", "true");
    await userEvent.click(ctl);
    expect(ctl).toHaveAttribute("aria-checked", "false");
  });

  it("toggles on Space and Enter when focused", async () => {
    const onChange = vi.fn();
    const { getByRole } = render(<Checkbox checked={false} onChange={onChange} />);
    const box = getByRole("checkbox");
    box.focus();
    expect(box).toHaveFocus();

    await userEvent.keyboard("[Space]");
    expect(onChange).toHaveBeenCalledTimes(1);

    await userEvent.keyboard("{Enter}");
    expect(onChange).toHaveBeenCalledTimes(2);
  });

  it("is inert when disabled — disabled attr, dimmed, no onChange", async () => {
    const onChange = vi.fn();
    const { getByRole } = render(<Checkbox checked={false} onChange={onChange} disabled />);
    const box = getByRole("checkbox");
    expect(box).toBeDisabled();
    expect(box.className).toContain("disabled:opacity-50");
    expect(box.className).toContain("disabled:cursor-not-allowed");
    await userEvent.click(box);
    box.focus();
    await userEvent.keyboard("[Space]");
    expect(onChange).not.toHaveBeenCalled();
  });

  it("reports aria-checked=\"mixed\" and a minus (not a check) when indeterminate", () => {
    const { getByRole } = render(<Checkbox checked={false} indeterminate onChange={() => {}} />);
    const box = getByRole("checkbox");
    expect(box).toHaveAttribute("aria-checked", "mixed");
    // Filled surface, but the mark is the bar, not the check glyph.
    expect(box.className).toContain("bg-primary");
    expect(box.querySelector("svg")).toBeNull();
    expect(box.querySelector("span")).not.toBeNull();
  });

  it("renders a clickable label that names the control and toggles it", async () => {
    const onChange = vi.fn();
    const { getByRole, getByText } = render(
      <Checkbox checked={false} onChange={onChange} label="Email me" />
    );
    // Accessible name comes from the associated label.
    const box = getByRole("checkbox", { name: "Email me" });
    expect(box).toBeInTheDocument();

    // Clicking the label toggles the box exactly once.
    await userEvent.click(getByText("Email me"));
    expect(onChange).toHaveBeenCalledOnce();
  });

  it("keeps the box on the label's first line, so a two-line label does not float it between lines", () => {
    const { getByRole } = render(
      <Checkbox
        checked={false}
        onChange={() => {}}
        label={
          <span>
            <span className="block">Analytics</span>
            <span className="block">Pageviews, visitors and events.</span>
          </span>
        }
      />
    );
    const slot = getByRole("checkbox").parentElement!;
    // A one-line-tall slot (the text-sm line) that centres the box…
    expect(slot.className).toContain("h-5");
    expect(slot.className).toContain("items-center");
    // …at the TOP of the row, not the middle of the whole label.
    const row = slot.parentElement!;
    expect(row.className).toContain("items-start");
    expect(row.className).not.toContain("items-center");
  });

  it("does not toggle from the label when disabled", async () => {
    const onChange = vi.fn();
    const { getByText } = render(
      <Checkbox checked={false} onChange={onChange} label="Email me" disabled />
    );
    await userEvent.click(getByText("Email me"));
    expect(onChange).not.toHaveBeenCalled();
  });
});
