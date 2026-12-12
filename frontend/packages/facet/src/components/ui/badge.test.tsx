import { describe, it, expect } from "vitest";
import { render } from "@testing-library/react";
import { Badge } from "./badge";

describe("Badge", () => {
  it("is a sharp chip carrying the variant class", () => {
    const { getByText } = render(<Badge variant="brand">Owner</Badge>);
    const el = getByText("Owner");
    expect(el.className).toContain("rounded-none");
    expect(el.className).not.toMatch(/rounded-full/);
    expect(el.className).toContain("text-brand-orange");
  });

  it("defaults to neutral / md", () => {
    const { getByText } = render(<Badge>srp</Badge>);
    const el = getByText("srp");
    expect(el.className).toContain("text-neutral-400");
    expect(el.className).toContain("text-xs");
  });

  it("supports the sm size and success variant", () => {
    const { getByText } = render(
      <Badge variant="success" size="sm">
        This device
      </Badge>
    );
    const el = getByText("This device");
    expect(el.className).toContain("text-green-400");
    expect(el.className).toContain("text-[10px]");
  });
});
