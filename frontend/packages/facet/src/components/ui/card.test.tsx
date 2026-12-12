import { describe, it, expect } from "vitest";
import { render } from "@testing-library/react";
import { Card, CardHeader, CardContent, CardFooter, CardTitle, CardDescription } from "./card";

describe("Card", () => {
  it("default variant is opaque, square, hairline-bordered (no glass)", () => {
    const { container } = render(<Card>x</Card>);
    const card = container.firstChild as HTMLElement;
    expect(card.className).toContain("rounded-none");
    expect(card.className).toContain("bg-card");
    expect(card.className).toContain("border-border");
    expect(card.className).not.toContain("backdrop-blur");
    expect(card.className).not.toMatch(/\/\[?0?\.?0?8/); // no /[0.08] translucency
  });

  it("propagates variant to header via context", () => {
    const { getByTestId } = render(
      <Card variant="default">
        <CardHeader data-testid="h">h</CardHeader>
      </Card>
    );
    expect(getByTestId("h").className).toContain("border-b");
  });

  it("renders title and description slots", () => {
    const { getByText } = render(
      <Card>
        <CardTitle>T</CardTitle>
        <CardDescription>D</CardDescription>
        <CardContent>C</CardContent>
        <CardFooter>F</CardFooter>
      </Card>
    );
    expect(getByText("T").tagName).toBe("H2");
    expect(getByText("D")).toBeInTheDocument();
  });
});
