import { describe, it, expect } from "vitest";
import { createRef } from "react";
import { render } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { RailGrid, RailGridTile } from "./RailGrid";

describe("RailGrid", () => {
  it("renders the signature gap-px hairline grid container", () => {
    const { container } = render(
      <RailGrid>
        <RailGridTile>A</RailGridTile>
      </RailGrid>
    );
    const grid = container.firstElementChild as HTMLElement;
    expect(grid.tagName).toBe("DIV");
    // gap-px + bg-border on the container is what bleeds through as hairlines.
    expect(grid.className).toContain("grid");
    expect(grid.className).toContain("gap-px");
    expect(grid.className).toContain("bg-border");
    expect(grid.className).toContain("border-border");
    expect(grid.className).toContain("rounded-none");
  });

  it("defaults to a responsive auto-fill track at 180px min tile width", () => {
    const { container } = render(<RailGrid />);
    const grid = container.firstElementChild as HTMLElement;
    expect(grid.style.gridTemplateColumns).toBe(
      "repeat(auto-fill, minmax(180px, 1fr))"
    );
  });

  it("honours a custom minTileWidth", () => {
    const { container } = render(<RailGrid minTileWidth={240} />);
    const grid = container.firstElementChild as HTMLElement;
    expect(grid.style.gridTemplateColumns).toBe(
      "repeat(auto-fill, minmax(240px, 1fr))"
    );
  });

  it("uses a fixed column count when `columns` is set, overriding minTileWidth", () => {
    const { container } = render(<RailGrid columns={4} minTileWidth={240} />);
    const grid = container.firstElementChild as HTMLElement;
    expect(grid.style.gridTemplateColumns).toBe("repeat(4, minmax(0, 1fr))");
  });

  it("merges a consumer className and forwards a ref", () => {
    const ref = createRef<HTMLDivElement>();
    const { container } = render(<RailGrid ref={ref} className="mt-4" />);
    const grid = container.firstElementChild as HTMLElement;
    expect(grid.className).toContain("mt-4");
    expect(grid.className).toContain("gap-px");
    expect(ref.current).toBe(grid);
  });

  it("lets a consumer style override the generated grid template", () => {
    const { container } = render(
      <RailGrid style={{ gridTemplateColumns: "1fr 2fr", padding: "8px" }} />
    );
    const grid = container.firstElementChild as HTMLElement;
    expect(grid.style.gridTemplateColumns).toBe("1fr 2fr");
    expect(grid.style.padding).toBe("8px");
  });

  it("is presentational: adds no ARIA grid role, but forwards role/aria-* so consumers can opt into semantics", () => {
    const { queryByRole, rerender, getByRole } = render(
      <RailGrid>
        <RailGridTile>tile</RailGridTile>
      </RailGrid>
    );
    // Must NOT claim role="grid" without arrow-key roving.
    expect(queryByRole("grid")).toBeNull();

    rerender(
      <RailGrid role="list" aria-label="Stat tiles">
        <RailGridTile>tile</RailGridTile>
      </RailGrid>
    );
    expect(getByRole("list")).toHaveAttribute("aria-label", "Stat tiles");
  });

  it("is keyboard-transparent: focus flows straight through to interactive tile contents in order", async () => {
    const { getByText } = render(
      <RailGrid columns={2}>
        <RailGridTile>
          <button>First</button>
        </RailGridTile>
        <RailGridTile>
          <button>Second</button>
        </RailGridTile>
      </RailGrid>
    );
    await userEvent.tab();
    expect(getByText("First")).toHaveFocus();
    await userEvent.tab();
    expect(getByText("Second")).toHaveFocus();
  });
});

describe("RailGridTile", () => {
  it("paints the default bg-card surface with padding and passes through className", () => {
    const { getByText } = render(<RailGridTile className="col-span-2">cell</RailGridTile>);
    const tile = getByText("cell");
    expect(tile.className).toContain("bg-card");
    expect(tile.className).toContain("p-4");
    expect(tile.className).toContain("col-span-2");
  });

  it("forwards a ref to the underlying element", () => {
    const ref = createRef<HTMLDivElement>();
    render(<RailGridTile ref={ref}>x</RailGridTile>);
    expect(ref.current).toBeInstanceOf(HTMLDivElement);
  });
});
