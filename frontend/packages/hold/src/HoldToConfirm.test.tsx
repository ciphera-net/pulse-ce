import { act, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { HoldToConfirm } from "./HoldToConfirm";

const fill = (b: HTMLElement) => b.querySelector<HTMLElement>("[data-hold-fill]")!;

describe("HoldToConfirm", () => {
  beforeEach(() => vi.useFakeTimers());
  afterEach(() => vi.useRealTimers());

  const setup = (props: Partial<React.ComponentProps<typeof HoldToConfirm>> = {}) => {
    const onConfirm = vi.fn();
    render(<HoldToConfirm onConfirm={onConfirm} {...props}>Hold to delete</HoldToConfirm>);
    return { onConfirm, button: screen.getByRole("button", { name: "Hold to delete" }) };
  };

  it("confirms only after the full hold", () => {
    const { onConfirm, button } = setup();
    fireEvent.pointerDown(button, { button: 0, pointerId: 1 });
    act(() => vi.advanceTimersByTime(1599));
    expect(onConfirm).not.toHaveBeenCalled();
    act(() => vi.advanceTimersByTime(1));
    expect(onConfirm).toHaveBeenCalledTimes(1);
  });

  it("does nothing when released early", () => {
    const { onConfirm, button } = setup();
    fireEvent.pointerDown(button, { button: 0, pointerId: 1 });
    act(() => vi.advanceTimersByTime(700));
    fireEvent.pointerUp(button, { button: 0, pointerId: 1 });
    act(() => vi.advanceTimersByTime(5000));
    expect(onConfirm).not.toHaveBeenCalled();
  });

  it("cancels when the pointer drifts off the button", () => {
    const { onConfirm, button } = setup();
    fireEvent.pointerDown(button, { button: 0, pointerId: 1 });
    fireEvent.pointerMove(button, { pointerId: 1, clientX: 500, clientY: 500 });
    act(() => vi.advanceTimersByTime(5000));
    expect(onConfirm).not.toHaveBeenCalled();
  });

  it("ignores a secondary button", () => {
    const { onConfirm, button } = setup();
    fireEvent.pointerDown(button, { button: 2, pointerId: 1 });
    act(() => vi.advanceTimersByTime(5000));
    expect(onConfirm).not.toHaveBeenCalled();
  });

  it("holds with the keyboard, and a single Enter does not confirm", () => {
    const { onConfirm, button } = setup();
    fireEvent.keyDown(button, { key: "Enter" });
    act(() => vi.advanceTimersByTime(500));
    fireEvent.keyUp(button, { key: "Enter" });
    act(() => vi.advanceTimersByTime(5000));
    expect(onConfirm).not.toHaveBeenCalled();

    fireEvent.keyDown(button, { key: " " });
    act(() => vi.advanceTimersByTime(1600));
    expect(onConfirm).toHaveBeenCalledTimes(1);
  });

  it("animates a keyboard hold like a pointer hold", () => {
    const { button } = setup();
    fireEvent.keyDown(button, { key: "Enter" });
    expect(fill(button).style.transition).toContain("1600ms linear");
    expect(fill(button).style.clipPath).toBe("inset(0 0 0 0)");
  });

  it("confirms at once on an assistive-technology click (detail 0)", () => {
    const { onConfirm, button } = setup();
    fireEvent.click(button, { detail: 0 });
    expect(onConfirm).toHaveBeenCalledTimes(1);
  });

  it("does not confirm on a mouse click (detail 1)", () => {
    const { onConfirm, button } = setup();
    fireEvent.click(button, { detail: 1 });
    expect(onConfirm).not.toHaveBeenCalled();
  });

  it("does nothing while disabled", () => {
    const { onConfirm, button } = setup({ disabled: true });
    fireEvent.pointerDown(button, { button: 0, pointerId: 1 });
    fireEvent.click(button, { detail: 0 });
    act(() => vi.advanceTimersByTime(5000));
    expect(onConfirm).not.toHaveBeenCalled();
  });

  it("voids a hold when it becomes disabled midway", () => {
    const onConfirm = vi.fn();
    const { rerender } = render(<HoldToConfirm onConfirm={onConfirm}>Hold to delete</HoldToConfirm>);
    const button = screen.getByRole("button");
    fireEvent.pointerDown(button, { button: 0, pointerId: 1 });
    act(() => vi.advanceTimersByTime(800));
    rerender(<HoldToConfirm onConfirm={onConfirm} disabled>Hold to delete</HoldToConfirm>);
    act(() => vi.advanceTimersByTime(5000));
    expect(onConfirm).not.toHaveBeenCalled();
  });

  it("calls the latest onConfirm when a re-render happens mid-hold", () => {
    const first = vi.fn();
    const second = vi.fn();
    const { rerender } = render(<HoldToConfirm onConfirm={first}>Hold to delete</HoldToConfirm>);
    fireEvent.pointerDown(screen.getByRole("button"), { button: 0, pointerId: 1 });
    act(() => vi.advanceTimersByTime(800));
    rerender(<HoldToConfirm onConfirm={second}>Hold to delete</HoldToConfirm>);
    act(() => vi.advanceTimersByTime(800));
    expect(first).not.toHaveBeenCalled();
    expect(second).toHaveBeenCalledTimes(1);
  });

  it("hides the duplicated label from assistive technology and inverts it under the fill", () => {
    const { button } = setup();
    expect(fill(button).getAttribute("aria-hidden")).toBe("true");
    expect(fill(button).className).toContain("bg-destructive");
    expect(fill(button).className).toContain("text-destructive-foreground");
  });

  it("fades instead of sweeping under reduced motion", () => {
    const mm = vi.spyOn(window, "matchMedia").mockImplementation((q: string) => ({
      matches: q.includes("reduce"), media: q, onchange: null,
      addEventListener: () => {}, removeEventListener: () => {}, addListener: () => {}, removeListener: () => {}, dispatchEvent: () => false,
    }) as unknown as MediaQueryList);
    const { button } = setup();
    fireEvent.pointerDown(button, { button: 0, pointerId: 1 });
    expect(fill(button).style.transition).toContain("opacity 1600ms linear");
    expect(fill(button).style.clipPath).toBe("inset(0 0 0 0)");
    mm.mockRestore();
  });
});
