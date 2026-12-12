import { describe, it, expect, vi } from "vitest";
import { render } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { createRef } from "react";
import { Banner } from "./Banner";

describe("Banner", () => {
  it("renders title, body, and the tone icon with title/body wired via aria", () => {
    const { getByRole, getByText } = render(
      <Banner tone="info" title="Heads up">
        Some supporting detail.
      </Banner>
    );
    const region = getByRole("status");
    expect(getByText("Heads up")).toBeInTheDocument();
    expect(getByText("Some supporting detail.")).toBeInTheDocument();
    // aria-labelledby points at the title node.
    const labelledby = region.getAttribute("aria-labelledby");
    expect(labelledby).toBeTruthy();
    expect(document.getElementById(labelledby!)).toHaveTextContent("Heads up");
    // aria-describedby points at the body node.
    const describedby = region.getAttribute("aria-describedby");
    expect(describedby).toBeTruthy();
    expect(document.getElementById(describedby!)).toHaveTextContent("Some supporting detail.");
  });

  it("omits aria-describedby when there is no body", () => {
    const { getByRole } = render(<Banner tone="neutral" title="Title only" />);
    expect(getByRole("status")).not.toHaveAttribute("aria-describedby");
  });

  it("maps tone to role: info/neutral are polite status, warning/danger are assertive alert", () => {
    const { getByRole, rerender } = render(<Banner tone="info" title="i" />);
    expect(getByRole("status")).toBeInTheDocument();
    rerender(<Banner tone="neutral" title="n" />);
    expect(getByRole("status")).toBeInTheDocument();
    rerender(<Banner tone="warning" title="w" />);
    expect(getByRole("alert")).toBeInTheDocument();
    rerender(<Banner tone="danger" title="d" />);
    expect(getByRole("alert")).toBeInTheDocument();
  });

  it("applies the alpha-wash surface + hairline border per tone, always rounded-none", () => {
    const { getByRole } = render(<Banner tone="danger" title="Payment failed" />);
    const region = getByRole("alert");
    expect(region.className).toContain("rounded-none");
    expect(region.className).toContain("bg-destructive/10");
    expect(region.className).toContain("border-destructive/30");
  });

  it("renders the action slot", () => {
    const { getByRole } = render(
      <Banner tone="info" title="Update available" action={<button>Reload</button>} />
    );
    expect(getByRole("button", { name: "Reload" })).toBeInTheDocument();
  });

  it("renders no dismiss button when onDismiss is absent", () => {
    const { queryByRole } = render(<Banner tone="info" title="No dismiss" />);
    expect(queryByRole("button", { name: "Dismiss" })).toBeNull();
  });

  it("fires onDismiss on click of the dismiss button", async () => {
    const onDismiss = vi.fn();
    const { getByRole } = render(
      <Banner tone="warning" title="Session expiring" onDismiss={onDismiss} />
    );
    await userEvent.click(getByRole("button", { name: "Dismiss" }));
    expect(onDismiss).toHaveBeenCalledOnce();
  });

  it("dismiss button is keyboard reachable and activates on Enter and Space", async () => {
    const onDismiss = vi.fn();
    const { getByRole } = render(
      <Banner tone="danger" title="Delete failed" onDismiss={onDismiss} />
    );
    const dismiss = getByRole("button", { name: "Dismiss" });
    // Tab moves focus to the dismiss button (it is the only focusable child).
    await userEvent.tab();
    expect(dismiss).toHaveFocus();
    await userEvent.keyboard("{Enter}");
    expect(onDismiss).toHaveBeenCalledTimes(1);
    await userEvent.keyboard(" ");
    expect(onDismiss).toHaveBeenCalledTimes(2);
  });

  it("forwards ref to the container element", () => {
    const ref = createRef<HTMLDivElement>();
    render(<Banner ref={ref} tone="neutral" title="With ref" />);
    expect(ref.current).toBeInstanceOf(HTMLDivElement);
    expect(ref.current).toHaveAttribute("role", "status");
  });
});
