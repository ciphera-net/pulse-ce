import { act, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { HoldDialog } from "./HoldDialog";

const hold = (ms = 1600) => {
  fireEvent.pointerDown(screen.getByRole("button", { name: /Hold to delete|Checking/ }), { button: 0, pointerId: 1 });
  act(() => vi.advanceTimersByTime(ms));
};

describe("HoldDialog", () => {
  beforeEach(() => vi.useFakeTimers());
  afterEach(() => vi.useRealTimers());

  const setup = (props: Partial<React.ComponentProps<typeof HoldDialog>> = {}) => {
    const onOpenChange = vi.fn();
    const onConfirm = vi.fn();
    render(
      <HoldDialog open onOpenChange={onOpenChange} title="Delete Pulse?" description="Scheduled for deletion with a 7-day grace period." holdLabel="Hold to delete" onConfirm={onConfirm} {...props} />,
    );
    return { onOpenChange, onConfirm };
  };

  it("shows the question, the consequence, Cancel and the hold", () => {
    setup();
    const dialog = screen.getByRole("dialog");
    expect(dialog.textContent).toContain("Delete Pulse?");
    expect(dialog.getAttribute("aria-describedby")).toBeTruthy();
    expect(document.getElementById(dialog.getAttribute("aria-describedby")!)!.textContent).toContain("7-day grace");
    expect(screen.getByRole("button", { name: "Cancel" })).toBeTruthy();
    expect(screen.getByRole("button", { name: "Hold to delete" })).toBeTruthy();
  });

  it("takes a node for its title: an icon and words, in the heading, naming the dialog", () => {
    setup({
      title: (
        <span className="flex items-center gap-2">
          <svg aria-hidden="true" data-testid="title-icon" />
          Delete Pulse?
        </span>
      ),
    });
    const heading = screen.getByRole("heading", { level: 3, name: "Delete Pulse?" });
    expect(heading.contains(screen.getByTestId("title-icon"))).toBe(true);
    expect(screen.getByRole("dialog", { name: "Delete Pulse?" })).toBeTruthy();
  });

  it("confirms and closes after the hold", () => {
    const { onOpenChange, onConfirm } = setup();
    hold();
    expect(onConfirm).toHaveBeenCalledTimes(1);
    expect(onOpenChange).toHaveBeenCalledWith(false);
  });

  it("Cancel closes without confirming", () => {
    const { onOpenChange, onConfirm } = setup();
    fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
    expect(onOpenChange).toHaveBeenCalledWith(false);
    expect(onConfirm).not.toHaveBeenCalled();
  });

  it("keeps the hold off until the action is ready", () => {
    const { onConfirm } = setup({ disabled: true });
    expect((screen.getByRole("button", { name: "Hold to delete" }) as HTMLButtonElement).disabled).toBe(true);
    hold();
    expect(onConfirm).not.toHaveBeenCalled();
  });

  it("waits for a pre-step, then closes", async () => {
    let resolve!: () => void;
    const { onOpenChange } = setup({ onConfirm: () => new Promise<void>((r) => { resolve = r }) });
    hold();
    expect(screen.getByRole("button", { name: "Checking…" })).toBeTruthy();
    expect((screen.getByRole("button", { name: "Cancel" }) as HTMLButtonElement).disabled).toBe(true);
    expect(onOpenChange).not.toHaveBeenCalled();
    await act(async () => { resolve() });
    expect(onOpenChange).toHaveBeenCalledWith(false);
  });

  it("stays open when the pre-step fails", async () => {
    let reject!: () => void;
    const { onOpenChange } = setup({ onConfirm: () => new Promise<void>((_, r) => { reject = r }) });
    hold();
    await act(async () => { reject() });
    expect(onOpenChange).not.toHaveBeenCalled();
    expect(screen.getByRole("button", { name: "Hold to delete" })).toBeTruthy();
  });

  it("shows a pre-step error as an alert", () => {
    setup({ error: "That password is not right." });
    expect(screen.getByRole("alert").textContent).toBe("That password is not right.");
  });
});
