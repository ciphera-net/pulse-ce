import { describe, it, expect, vi } from "vitest";
import { render } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { AuthErrorState } from "./AuthErrorState";
import { AUTH_ERROR_DETAILS } from "../utils/authErrors";

const primary = { label: "Start sign-in again", onClick: () => {} };

describe("AuthErrorState", () => {
  it("takes its heading and explanation from the shared vocabulary, not the caller", () => {
    const { getByRole, getByText } = render(
      <AuthErrorState type="stale_attempt" primaryAction={primary} />
    );
    const region = getByRole("alert");
    expect(getByText(AUTH_ERROR_DETAILS.stale_attempt.title)).toBeInTheDocument();
    expect(getByText(AUTH_ERROR_DETAILS.stale_attempt.description)).toBeInTheDocument();

    const labelledby = region.getAttribute("aria-labelledby");
    expect(document.getElementById(labelledby!)).toHaveTextContent(
      AUTH_ERROR_DETAILS.stale_attempt.title
    );
    const describedby = region.getAttribute("aria-describedby");
    expect(document.getElementById(describedby!)).toHaveTextContent(
      AUTH_ERROR_DETAILS.stale_attempt.description
    );
  });

  it("never leaks a developer string — every type renders human copy", () => {
    const types = Object.keys(AUTH_ERROR_DETAILS) as (keyof typeof AUTH_ERROR_DETAILS)[];
    for (const type of types) {
      const { getByRole, unmount } = render(
        <AuthErrorState type={type} primaryAction={primary} />
      );
      expect(getByRole("alert")).toHaveTextContent(AUTH_ERROR_DETAILS[type].title);
      expect(getByRole("alert")).not.toHaveTextContent(/invalid state/i);
      unmount();
    }
  });

  it("runs the primary recovery action on click", async () => {
    const onClick = vi.fn();
    const { getByRole } = render(
      <AuthErrorState
        type="stale_attempt"
        primaryAction={{ label: "Start sign-in again", onClick }}
      />
    );
    await userEvent.click(getByRole("button", { name: "Start sign-in again" }));
    expect(onClick).toHaveBeenCalledTimes(1);
  });

  it("derives the retry control from the type's retryable flag, not a message string", () => {
    const onRetry = vi.fn();
    // network is retryable → retry offered
    const { queryByRole, rerender } = render(
      <AuthErrorState type="network" primaryAction={primary} onRetry={onRetry} />
    );
    expect(queryByRole("button", { name: "Try again" })).toBeInTheDocument();

    // stale_attempt is not retryable → retrying the same code cannot succeed,
    // so the control is withheld even though a handler was supplied.
    rerender(<AuthErrorState type="stale_attempt" primaryAction={primary} onRetry={onRetry} />);
    expect(queryByRole("button", { name: "Try again" })).not.toBeInTheDocument();
  });

  it("omits retry when no handler is given, even for a retryable type", () => {
    const { queryByRole } = render(<AuthErrorState type="network" primaryAction={primary} />);
    expect(queryByRole("button", { name: "Try again" })).not.toBeInTheDocument();
  });

  it("renders the secondary escape hatch only when provided", async () => {
    const onClick = vi.fn();
    const { queryByRole, rerender, getByRole } = render(
      <AuthErrorState type="server" primaryAction={primary} />
    );
    expect(queryByRole("button", { name: "Back to the homepage" })).not.toBeInTheDocument();

    rerender(
      <AuthErrorState
        type="server"
        primaryAction={primary}
        secondaryAction={{ label: "Back to the homepage", onClick }}
      />
    );
    await userEvent.click(getByRole("button", { name: "Back to the homepage" }));
    expect(onClick).toHaveBeenCalledTimes(1);
  });

  it("disables every action while busy so recovery cannot be double-fired", () => {
    const { getAllByRole } = render(
      <AuthErrorState
        type="network"
        primaryAction={primary}
        secondaryAction={{ label: "Home", onClick: () => {} }}
        onRetry={() => {}}
        busy
      />
    );
    for (const button of getAllByRole("button")) {
      expect(button).toBeDisabled();
    }
  });

  it("lets an app override the copy when it knows strictly more", () => {
    const { getByText, queryByText } = render(
      <AuthErrorState
        type="server"
        title="Billing is offline"
        description="Your data is safe."
        primaryAction={primary}
      />
    );
    expect(getByText("Billing is offline")).toBeInTheDocument();
    expect(queryByText(AUTH_ERROR_DETAILS.server.title)).not.toBeInTheDocument();
  });
});
