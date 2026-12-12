import { describe, it, expect } from "vitest";
import { render } from "@testing-library/react";
import { Stepper, StepIndicator } from "./Stepper";

describe("Stepper", () => {
  it("marks the active step and numbers each", () => {
    const { getByText, getAllByRole } = render(
      <Stepper steps={[{ label: "Account" }, { label: "Password" }, { label: "Verify" }]} current={1} />
    );
    expect(getByText("Account")).toBeInTheDocument();
    expect(getByText("02")).toBeInTheDocument();
    const active = getAllByRole("listitem")[1]!;
    expect(active).toHaveAttribute("aria-current", "step");
    expect(active.className).toContain("bg-card");
  });
});

describe("StepIndicator", () => {
  it("renders sharp progress pills with the right count and current value", () => {
    const { getByRole, container } = render(<StepIndicator total={4} current={2} />);
    expect(getByRole("progressbar")).toHaveAttribute("aria-valuenow", "3");
    const pills = container.querySelectorAll("div.h-1\\.5");
    expect(pills.length).toBe(4);
    pills.forEach((p) => expect(p.className).not.toMatch(/rounded-full/));
  });
});
