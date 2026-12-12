import { describe, it, expect } from "vitest";
import { render } from "@testing-library/react";
import PasswordStrengthBar from "./PasswordStrengthBar";

describe("PasswordStrengthBar", () => {
  it("renders nothing for empty password", () => {
    const { container } = render(<PasswordStrengthBar password="" />);
    expect(container.firstChild).toBeNull();
  });
  it("renders 4 sharp segments and a label for a strong password", () => {
    const { container, getByText } = render(
      <PasswordStrengthBar password="correct-horse-battery-staple-2026" />
    );
    const segs = container.querySelectorAll("div.h-1");
    expect(segs.length).toBe(4);
    segs.forEach((s) => expect(s.className).toContain("rounded-none"));
    expect(getByText("Strong")).toBeInTheDocument();
  });
  it("marks a weak password", () => {
    const { getByText } = render(<PasswordStrengthBar password="aaa" />);
    expect(getByText("Weak")).toBeInTheDocument();
  });
});
