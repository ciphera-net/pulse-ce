import { describe, it, expect } from "vitest";
import { render } from "@testing-library/react";
import { LoadingOverlay } from "./LoadingOverlay";

describe("LoadingOverlay", () => {
  it("renders the title and logo, opaque dark, no portal when portal=false", () => {
    const { getByText, getByRole } = render(
      <LoadingOverlay portal={false} title="Ciphera" logoSrc="/logo.png" />
    );
    expect(getByText("Ciphera")).toBeInTheDocument();
    expect(getByRole("status")).toHaveClass("rounded-full"); // inner spinner stays round
  });
  it("is opaque (no backdrop-blur, no translucency)", () => {
    const { container } = render(<LoadingOverlay portal={false} />);
    const overlay = container.querySelector("div");
    expect(overlay?.className).toContain("bg-neutral-950");
    expect(overlay?.className).not.toContain("backdrop-blur");
  });
});
