import { describe, it, expect, vi } from "vitest";
import { render } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { Button, buttonVariants } from "./button";

describe("Button", () => {
  it("is sharp by default (no rounded-lg, primary = orange)", () => {
    const { getByRole } = render(<Button>Go</Button>);
    const btn = getByRole("button");
    expect(btn.className).toContain("rounded-none");
    expect(btn.className).not.toMatch(/rounded-(sm|md|lg|xl)/);
    expect(btn.className).toContain("bg-primary");
  });

  it("uses the house motion curve for its color transitions", () => {
    const { getByRole } = render(<Button>Go</Button>);
    const btn = getByRole("button");
    expect(btn.className).toContain("duration-fast");
    expect(btn.className).toContain("ease-apple");
    expect(btn.className).not.toContain("duration-200");
    expect(btn.className).not.toContain("ease-in-out");
  });

  it("shows a spinner and disables when isLoading", () => {
    const { getByRole } = render(<Button isLoading>Save</Button>);
    expect(getByRole("button")).toBeDisabled();
    expect(getByRole("status")).toBeInTheDocument();
  });

  it("renders as child element when asChild", () => {
    const { getByRole } = render(
      <Button asChild>
        <a href="/x">Link</a>
      </Button>
    );
    expect(getByRole("link")).toHaveAttribute("href", "/x");
  });

  it("fires onClick", async () => {
    const onClick = vi.fn();
    const { getByRole } = render(<Button onClick={onClick}>Tap</Button>);
    await userEvent.click(getByRole("button"));
    expect(onClick).toHaveBeenCalledOnce();
  });

  it("buttonVariants exposes the variant map", () => {
    expect(buttonVariants({ variant: "ghost" })).toContain("hover:bg-accent");
  });
});
