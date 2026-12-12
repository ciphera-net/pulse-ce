import { describe, it, expect } from "vitest";
import { render, screen } from "@testing-library/react";
import { Tooltip, tooltipContentClassName } from "./Tooltip";

describe("Tooltip", () => {
  it("renders the trigger child", () => {
    render(
      <Tooltip content="A seat is any developer reviewed this period.">
        <button>info</button>
      </Tooltip>
    );
    expect(screen.getByText("info")).toBeInTheDocument();
  });

  it("renders only the trigger when disabled (no extra wrappers)", () => {
    const { container } = render(
      <Tooltip content="hidden" disabled>
        <button>solo</button>
      </Tooltip>
    );
    expect(screen.getByText("solo")).toBeInTheDocument();
    expect(container.querySelectorAll("button")).toHaveLength(1);
  });

  it("renders only the trigger when content is empty", () => {
    render(
      <Tooltip content="">
        <button>bare</button>
      </Tooltip>
    );
    expect(screen.getByText("bare")).toBeInTheDocument();
  });

  it("content surface is sharp and bordered (Facet invariant)", () => {
    expect(tooltipContentClassName).toContain("rounded-none");
    expect(tooltipContentClassName).not.toMatch(/rounded-full|rounded-lg|rounded-md/);
    // Dark glass in every theme (facet.css, .facet-glass-dark), with no fill,
    // border colour or shadow utility competing with the class.
    expect(tooltipContentClassName).toContain("facet-glass-dark");
    expect(tooltipContentClassName).toMatch(/(^|\s)border(\s|$)/);
    expect(tooltipContentClassName).not.toMatch(/(^|\s)(bg|shadow)-|border-neutral-/);
  });
});
