import { describe, it, expect, vi } from "vitest";
import { render } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { SidebarSimple } from "@phosphor-icons/react";
import { TopBar, SidebarToggle } from "./TopBar";

/** The glyph's own markup, independent of the wrapper's classes. */
const glyph = (ui: React.ReactElement) =>
  render(ui).container.querySelector("svg")!.innerHTML;

describe("TopBar", () => {
  it("renders each slot", () => {
    const { getByText } = render(
      <TopBar leading={<span>lead</span>} breadcrumb={<span>crumbs</span>} actions={<span>acts</span>} />,
    );
    expect(getByText("lead")).toBeTruthy();
    expect(getByText("crumbs")).toBeTruthy();
    expect(getByText("acts")).toBeTruthy();
  });

  it("is hidden below the md breakpoint, where the mobile header takes over", () => {
    const { container } = render(<TopBar breadcrumb={<span>c</span>} />);
    const bar = container.firstElementChild as HTMLElement;
    expect(bar.className).toContain("hidden");
    expect(bar.className).toContain("md:flex");
  });

  it("omits the actions cluster entirely when there are none", () => {
    const { container } = render(<TopBar breadcrumb={<span>c</span>} />);
    expect(container.firstElementChild!.children).toHaveLength(1);
  });
});

describe("SidebarToggle", () => {
  it("names the ACTION it will perform, not the current state", () => {
    const { getByRole, rerender } = render(<SidebarToggle collapsed onToggle={() => {}} />);
    expect(getByRole("button", { name: "Expand sidebar" })).toBeTruthy();
    rerender(<SidebarToggle collapsed={false} onToggle={() => {}} />);
    expect(getByRole("button", { name: "Collapse sidebar" })).toBeTruthy();
  });

  it("reports expanded state to assistive technology", () => {
    const { getByRole, rerender } = render(<SidebarToggle collapsed onToggle={() => {}} />);
    expect(getByRole("button").getAttribute("aria-expanded")).toBe("false");
    rerender(<SidebarToggle collapsed={false} onToggle={() => {}} />);
    expect(getByRole("button").getAttribute("aria-expanded")).toBe("true");
  });

  it("fires onToggle on click", async () => {
    const onToggle = vi.fn();
    const { getByRole } = render(<SidebarToggle collapsed onToggle={onToggle} />);
    await userEvent.click(getByRole("button"));
    expect(onToggle).toHaveBeenCalledOnce();
  });

  // 🔴 The regression this exists to catch: the toggle used to swap between two
  // DIFFERENT glyphs (CaretDoubleLeft/CaretDoubleRight) while Pulse held one
  // SidebarSimple and varied only its weight. Comparing against the real
  // Phosphor component pins BOTH halves — the glyph identity and the two
  // weights — so reverting to an icon swap fails by name rather than by a
  // vague snapshot diff.
  it("renders ONE glyph — Pulse's SidebarSimple — and carries state in its weight", () => {
    const collapsed = glyph(<SidebarToggle collapsed onToggle={() => {}} />);
    const open = glyph(<SidebarToggle collapsed={false} onToggle={() => {}} />);

    // The two states must be visually distinguishable at all.
    expect(collapsed).not.toEqual(open);

    // And each must be the exact glyph+weight Pulse draws in the same position.
    expect(collapsed).toEqual(glyph(<SidebarSimple weight="regular" />));
    expect(open).toEqual(glyph(<SidebarSimple weight="fill" />));
  });
});
