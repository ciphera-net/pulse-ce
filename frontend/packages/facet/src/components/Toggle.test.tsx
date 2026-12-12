import { describe, it, expect, vi } from "vitest";
import { render } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { Toggle } from "./Toggle";

describe("Toggle", () => {
  it("is an accessible square switch reflecting checked", () => {
    const { getByRole } = render(<Toggle checked onChange={() => {}} />);
    const sw = getByRole("switch");
    expect(sw).toHaveAttribute("aria-checked", "true");
    expect(sw.className).toContain("rounded-none");
    expect(sw.className).toContain("bg-primary");
  });

  it("fires onChange on click, not when disabled", async () => {
    const onChange = vi.fn();
    const { getByRole, rerender } = render(<Toggle checked={false} onChange={onChange} />);
    await userEvent.click(getByRole("switch"));
    expect(onChange).toHaveBeenCalledOnce();
    rerender(<Toggle checked={false} onChange={onChange} disabled />);
    await userEvent.click(getByRole("switch"));
    expect(onChange).toHaveBeenCalledOnce();
  });

  it("uses the house motion curve on the track and the thumb", () => {
    const { getByRole } = render(<Toggle checked onChange={() => {}} />);
    const sw = getByRole("switch");
    expect(sw.className).toContain("duration-fast");
    expect(sw.className).toContain("ease-apple");
    expect(sw.className).not.toContain("duration-200");
    expect(sw.className).not.toContain("ease-in-out");

    const thumb = sw.querySelector("span");
    expect(thumb?.className).toContain("duration-base");
    expect(thumb?.className).toContain("ease-apple");
    expect(thumb?.className).not.toContain("duration-200");
    expect(thumb?.className).not.toContain("ease-in-out");
  });

  it("forwards id and aria-label onto the switch, resolving its accessible name", () => {
    const { getByRole } = render(
      <Toggle checked={false} onChange={() => {}} id="dark-mode" aria-label="Dark mode" />
    );
    const sw = getByRole("switch", { name: "Dark mode" });
    expect(sw).toHaveAttribute("id", "dark-mode");
  });

  it("resolves its accessible name via aria-labelledby", () => {
    const { getByRole } = render(
      <>
        <span id="notif-label">Notifications</span>
        <Toggle checked={false} onChange={() => {}} aria-labelledby="notif-label" />
      </>
    );
    const sw = getByRole("switch", { name: "Notifications" });
    expect(sw).toHaveAttribute("aria-labelledby", "notif-label");
  });

  it("forwards aria-describedby and name onto the switch", () => {
    const { getByRole } = render(
      <>
        <span id="hint">Toggles dark mode for this device</span>
        <Toggle
          checked={false}
          onChange={() => {}}
          aria-describedby="hint"
          name="darkMode"
        />
      </>
    );
    const sw = getByRole("switch");
    expect(sw).toHaveAttribute("aria-describedby", "hint");
    expect(sw).toHaveAttribute("name", "darkMode");
  });
});
