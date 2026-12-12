import { describe, it, expect } from "vitest";
import { render } from "@testing-library/react";
import { forwardRef } from "react";
import { Breadcrumb } from "./Breadcrumb";

const Link = forwardRef<HTMLAnchorElement, any>(({ href, children, ...rest }, ref) => (
  <a ref={ref} href={href} {...rest}>
    {children}
  </a>
));

describe("Breadcrumb", () => {
  it("renders nothing for an empty trail", () => {
    const { container } = render(<Breadcrumb items={[]} LinkComponent={Link} />);
    expect(container.querySelector("nav")).toBeNull();
  });

  it("marks only the last crumb as the current page", () => {
    const { getAllByRole, container } = render(
      <Breadcrumb
        items={[
          { label: "Home", href: "/" },
          { label: "Sites", href: "/sites" },
          { label: "Detail", href: "/sites/1" },
        ]}
        LinkComponent={Link}
      />,
    );
    const current = container.querySelectorAll('[aria-current="page"]');
    expect(current).toHaveLength(1);
    expect(current[0]!.textContent).toBe("Detail");
    // The current page is not a link — only the two ancestors are.
    expect(getAllByRole("link")).toHaveLength(2);
  });

  it("never links the last crumb even when it carries an href", () => {
    const { queryAllByRole } = render(
      <Breadcrumb items={[{ label: "Only", href: "/only" }]} LinkComponent={Link} />,
    );
    expect(queryAllByRole("link")).toHaveLength(0);
  });

  it("renders static text when no LinkComponent is supplied", () => {
    const { queryAllByRole, getByText } = render(
      <Breadcrumb items={[{ label: "A", href: "/a" }, { label: "B" }]} />,
    );
    expect(queryAllByRole("link")).toHaveLength(0);
    expect(getByText("A")).toBeTruthy();
  });

  it("puts one separator between crumbs, never a trailing one", () => {
    const { container } = render(
      <Breadcrumb
        items={[{ label: "A", href: "/a" }, { label: "B", href: "/b" }, { label: "C" }]}
        LinkComponent={Link}
        separator={<span data-testid="sep">/</span>}
      />,
    );
    expect(container.querySelectorAll('[data-testid="sep"]')).toHaveLength(2);
  });

  it("accepts a node as a label so a crumb can be a control", () => {
    const { getByRole } = render(
      <Breadcrumb
        items={[{ label: <button>picker</button> }]}
        LinkComponent={Link}
      />,
    );
    expect(getByRole("button", { name: "picker" })).toBeTruthy();
  });
});
