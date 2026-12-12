import { describe, it, expect, vi } from "vitest";
import { render } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { forwardRef } from "react";
import { NavRail, type NavRailGroup } from "./NavRail";

const Link = forwardRef<HTMLAnchorElement, any>(({ href, children, ...rest }, ref) => (
  <a ref={ref} href={href} {...rest}>
    {children}
  </a>
));

const Icon = (props: { className?: string; weight?: string }) => (
  <svg data-testid="icon" data-weight={props.weight} className={props.className} />
);

const groups: NavRailGroup[] = [
  {
    label: "Analytics",
    items: [
      { label: "Dashboard", href: "/sites/1", icon: Icon, shortcut: "G D" },
      { label: "Funnels", href: "/sites/1/funnels", icon: Icon, match: "prefix" },
    ],
  },
  {
    label: "Resources",
    items: [{ label: "Docs", href: "https://help.example", icon: Icon, external: true }],
  },
];

const base = { groups, LinkComponent: Link } as const;

describe("NavRail", () => {
  it("marks the exact-match item current and no other", () => {
    const { container } = render(<NavRail {...base} activePath="/sites/1" />);
    const current = container.querySelectorAll('[aria-current="page"]');
    expect(current).toHaveLength(1);
    expect(current[0]!.textContent).toContain("Dashboard");
  });

  it("keeps a prefix item current on its sub-pages, where an exact item would go dark", () => {
    const { container } = render(<NavRail {...base} activePath="/sites/1/funnels/abc" />);
    const current = container.querySelectorAll('[aria-current="page"]');
    expect(current).toHaveLength(1);
    expect(current[0]!.textContent).toContain("Funnels");
  });

  it("does not mark an exact item current on a deeper path", () => {
    const { container } = render(<NavRail {...base} activePath="/sites/1/journeys" />);
    const labels = [...container.querySelectorAll('[aria-current="page"]')].map((n) => n.textContent);
    expect(labels.some((l) => l?.includes("Dashboard"))).toBe(false);
  });

  it("lights the pending destination before the route commits", () => {
    const { container } = render(
      <NavRail {...base} activePath="/sites/1" pendingHref="/sites/1/funnels" />,
    );
    const labels = [...container.querySelectorAll('[aria-current="page"]')].map((n) => n.textContent);
    expect(labels.some((l) => l?.includes("Funnels"))).toBe(true);
  });

  it("never marks an external item current", () => {
    const { container } = render(<NavRail {...base} activePath="https://help.example" />);
    const labels = [...container.querySelectorAll('[aria-current="page"]')].map((n) => n.textContent);
    expect(labels.some((l) => l?.includes("Docs"))).toBe(false);
  });

  it("opens external items in a new tab with a safe rel", () => {
    const { getByText } = render(<NavRail {...base} activePath="/" />);
    const anchor = getByText("Docs").closest("a")!;
    expect(anchor.getAttribute("target")).toBe("_blank");
    expect(anchor.getAttribute("rel")).toContain("noopener");
  });

  it("fades labels to zero when collapsed rather than unmounting them", () => {
    const { getByText, rerender } = render(<NavRail {...base} activePath="/sites/1" />);
    expect((getByText("Dashboard") as HTMLElement).style.opacity).toBe("1");
    rerender(<NavRail {...base} activePath="/sites/1" collapsed />);
    // Still in the DOM — the row must not reflow as the rail animates.
    expect((getByText("Dashboard") as HTMLElement).style.opacity).toBe("0");
  });

  it("replaces group headings with a rule when collapsed", () => {
    const { queryByText, rerender } = render(<NavRail {...base} activePath="/sites/1" />);
    expect(queryByText("Analytics")).toBeTruthy();
    rerender(<NavRail {...base} activePath="/sites/1" collapsed />);
    expect(queryByText("Analytics")).toBeNull();
  });

  it("hides key hints when collapsed, where there is no room for them", () => {
    const { container, rerender } = render(<NavRail {...base} activePath="/sites/1" />);
    expect(container.querySelectorAll("kbd").length).toBeGreaterThan(0);
    rerender(<NavRail {...base} activePath="/sites/1" collapsed />);
    expect(container.querySelectorAll("kbd")).toHaveLength(0);
  });

  it("ignores collapsed entirely when fluid, so a drawer is never a rail", () => {
    const { getByText } = render(<NavRail {...base} activePath="/sites/1" collapsed fluid />);
    expect((getByText("Dashboard") as HTMLElement).style.opacity).toBe("1");
  });

  it("animates width between the two widths, and sets none when fluid", () => {
    const { container, rerender } = render(<NavRail {...base} activePath="/x" collapsed />);
    const root = () => container.firstElementChild as HTMLElement;
    expect(root().style.width).toBe("64px");
    // A bare var() would silently void the shorthand — assert a real curve.
    expect(root().style.transition).toContain("cubic-bezier");
    rerender(<NavRail {...base} activePath="/x" />);
    expect(root().style.width).toBe("256px");
    rerender(<NavRail {...base} activePath="/x" fluid />);
    expect(root().style.width).toBe("");
  });

  it("gives the active item a filled icon and the others a regular one", () => {
    const { container } = render(<NavRail {...base} activePath="/sites/1" />);
    const weights = [...container.querySelectorAll("[data-testid=icon]")].map((n) =>
      n.getAttribute("data-weight"),
    );
    expect(weights).toContain("fill");
    expect(weights).toContain("regular");
    expect(weights.filter((w) => w === "fill")).toHaveLength(1);
  });

  it("reports navigation and item clicks separately", async () => {
    const onNavigate = vi.fn();
    const onItemClick = vi.fn();
    const { getByText } = render(
      <NavRail {...base} activePath="/x" onNavigate={onNavigate} onItemClick={onItemClick} />,
    );
    await userEvent.click(getByText("Dashboard"));
    expect(onNavigate).toHaveBeenCalledWith("/sites/1");
    expect(onItemClick).toHaveBeenCalledOnce();
  });

  it("renders the search trigger only when a handler is given", async () => {
    const onOpenSearch = vi.fn();
    const { queryByLabelText, rerender, getByLabelText } = render(
      <NavRail {...base} activePath="/x" />,
    );
    expect(queryByLabelText("Search...")).toBeNull();
    rerender(<NavRail {...base} activePath="/x" onOpenSearch={onOpenSearch} />);
    await userEvent.click(getByLabelText("Search..."));
    expect(onOpenSearch).toHaveBeenCalledOnce();
  });

  it("keeps the search trigger named when collapsed strips its visible label", () => {
    const { getByLabelText, container } = render(
      <NavRail {...base} activePath="/x" collapsed onOpenSearch={() => {}} />,
    );
    const btn = getByLabelText("Search...");
    expect(btn.textContent).toBe("");
    expect(container.querySelector("nav")).toBeTruthy();
  });

  it("passes navProps through to the nav, carrying tour and test anchors", () => {
    const { container } = render(
      <NavRail {...base} activePath="/x" navProps={{ "data-tour": "sidebar-nav" } as any} />,
    );
    expect(container.querySelector('nav[data-tour="sidebar-nav"]')).toBeTruthy();
  });

  it("renders header and footer slots", () => {
    const { getByText } = render(
      <NavRail {...base} activePath="/x" header={<span>logo</span>} footer={<span>help</span>} />,
    );
    expect(getByText("logo")).toBeTruthy();
    expect(getByText("help")).toBeTruthy();
  });

  // ── regressions ────────────────────────────────────────────────────────

  it("does not light a prefix item on a sibling route that merely shares its string prefix", () => {
    const g = [
      {
        label: "Admin",
        items: [
          { label: "Users", href: "/users", icon: Icon, match: "prefix" as const },
          { label: "Users Archive", href: "/users-archive", icon: Icon, match: "prefix" as const },
        ],
      },
    ];
    const { container } = render(
      <NavRail groups={g} LinkComponent={Link} activePath="/users-archive" />,
    );
    const current = [...container.querySelectorAll('[aria-current="page"]')];
    expect(current).toHaveLength(1);
    expect(current[0]!.textContent).toContain("Users Archive");
  });

  it("still lights a prefix item on its own sub-path and on itself", () => {
    const g = [
      { label: "A", items: [{ label: "Users", href: "/users", icon: Icon, match: "prefix" as const }] },
    ];
    for (const path of ["/users", "/users/42", "/users/42/edit"]) {
      const { container, unmount } = render(
        <NavRail groups={g} LinkComponent={Link} activePath={path} />,
      );
      expect(container.querySelectorAll('[aria-current="page"]')).toHaveLength(1);
      unmount();
    }
  });

  it("announces the shortcut it actually shows, translating glyphs to key names", () => {
    const { getByLabelText, rerender } = render(
      <NavRail {...base} activePath="/x" onOpenSearch={() => {}} />,
    );
    expect(getByLabelText("Search...").getAttribute("aria-keyshortcuts")).toBe("Meta+K");
    rerender(<NavRail {...base} activePath="/x" onOpenSearch={() => {}} searchShortcut="Ctrl K" />);
    expect(getByLabelText("Search...").getAttribute("aria-keyshortcuts")).toBe("Ctrl+K");
  });

  it("advertises no shortcut when none is shown", () => {
    const { getByLabelText } = render(
      <NavRail {...base} activePath="/x" onOpenSearch={() => {}} searchShortcut="" />,
    );
    expect(getByLabelText("Search...").getAttribute("aria-keyshortcuts")).toBeNull();
  });

  it("hands slot functions the EFFECTIVE collapsed state, so a fluid drawer's header is not half-collapsed", () => {
    const slot = ({ collapsed }: { collapsed: boolean }) => (
      <span>{collapsed ? "narrow" : "wide"}</span>
    );
    const { getByText, rerender } = render(
      <NavRail {...base} activePath="/x" collapsed header={slot} />,
    );
    expect(getByText("narrow")).toBeTruthy();
    // fluid forces expansion — the header must follow the rail, not the prop.
    rerender(<NavRail {...base} activePath="/x" collapsed fluid header={slot} />);
    expect(getByText("wide")).toBeTruthy();
  });
});
