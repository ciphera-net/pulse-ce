import { describe, it, expect } from "vitest";
import { render, screen } from "@testing-library/react";
import { Textarea } from "./textarea";

describe("Textarea", () => {
  it("is sharp, border-driven, and transitions colour on the house curve", () => {
    render(<Textarea aria-label="Notes" defaultValue="hello" />);
    const el = screen.getByRole("textbox", { name: "Notes" });
    expect(el.className).toContain("rounded-none");
    expect(el.className).toContain("border-input");
    // The curve every form control shares (17-09-2026): duration-fast on
    // ease-apple, never the browser default or a bare transition-colors.
    expect(el.className).toContain("transition-colors");
    expect(el.className).toContain("duration-fast");
    expect(el.className).toContain("ease-apple");
    expect(el.className).not.toContain("duration-200");
    expect(el.className).not.toContain("ease-in-out");
  });
});
