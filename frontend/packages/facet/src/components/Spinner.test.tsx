import { describe, it, expect } from "vitest";
import { render } from "@testing-library/react";
import { Spinner } from "./Spinner";

describe("Spinner", () => {
  it("renders an accessible status with the sanctioned circular shape", () => {
    const { getByRole } = render(<Spinner />);
    const el = getByRole("status");
    expect(el).toHaveClass("animate-spin", "rounded-full", "border-t-brand-orange");
  });
  it("applies the size map", () => {
    const { getByRole } = render(<Spinner size="lg" />);
    expect(getByRole("status")).toHaveClass("w-8", "h-8", "border-4");
  });
});
