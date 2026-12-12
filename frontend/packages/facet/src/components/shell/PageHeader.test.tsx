import { describe, it, expect } from "vitest";
import { render } from "@testing-library/react";
import { PageHeader } from "./PageHeader";

describe("PageHeader", () => {
  it("renders the title as the page's single h1", () => {
    const { getAllByRole } = render(<PageHeader title="Organizations" />);
    const headings = getAllByRole("heading", { level: 1 });
    expect(headings).toHaveLength(1);
    expect(headings[0]!.textContent).toBe("Organizations");
  });

  it("omits description, meta and actions when not supplied", () => {
    const { container } = render(<PageHeader title="Bare" />);
    expect(container.querySelector("p")).toBeNull();
    expect(container.textContent).toBe("Bare");
  });

  it("renders description, meta and actions when supplied", () => {
    const { getByText } = render(
      <PageHeader
        title="Users"
        description="Everyone with access"
        meta="42 total"
        actions={<button>Invite</button>}
      />,
    );
    expect(getByText("Everyone with access")).toBeTruthy();
    expect(getByText("42 total")).toBeTruthy();
    expect(getByText("Invite")).toBeTruthy();
  });

  it("hides the decorative icon from assistive technology", () => {
    const Icon = (props: { className?: string }) => <svg {...props} data-testid="icon" />;
    const { getByTestId } = render(<PageHeader title="X" icon={Icon} />);
    expect(getByTestId("icon").getAttribute("aria-hidden")).toBe("true");
  });
});
