import { act, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { UndoProvider, useUndo, type DeferredAction } from "./UndoProvider";

let api: ReturnType<typeof useUndo>;
function Grab() {
  api = useUndo();
  return null;
}
const mount = (windowMs?: number) => render(<UndoProvider windowMs={windowMs}><Grab /></UndoProvider>);
const action = (over: Partial<DeferredAction> = {}): DeferredAction & { commit: ReturnType<typeof vi.fn> } => ({
  message: "Site deleted",
  commit: vi.fn(),
  onUndo: vi.fn(),
  onCommitted: vi.fn(),
  onError: vi.fn(),
  ...over,
}) as DeferredAction & { commit: ReturnType<typeof vi.fn> };

describe("UndoProvider", () => {
  beforeEach(() => vi.useFakeTimers());
  afterEach(() => vi.useRealTimers());

  it("sends the request only when the window runs out", () => {
    mount();
    const a = action();
    act(() => api.defer(a));
    expect(screen.getByRole("status").textContent).toContain("Site deleted");
    act(() => vi.advanceTimersByTime(5999));
    expect(a.commit).not.toHaveBeenCalled();
    act(() => vi.advanceTimersByTime(1));
    expect(a.commit).toHaveBeenCalledWith({ keepalive: false });
    expect(a.onCommitted).toHaveBeenCalled();
    expect(screen.queryByRole("status")).toBeNull();
  });

  it("Undo puts the item back and sends nothing", () => {
    mount();
    const a = action();
    act(() => api.defer(a));
    fireEvent.click(screen.getByRole("button", { name: "Undo" }));
    act(() => vi.advanceTimersByTime(60_000));
    expect(a.onUndo).toHaveBeenCalledTimes(1);
    expect(a.commit).not.toHaveBeenCalled();
    expect(screen.queryByRole("status")).toBeNull();
  });

  it("confirming a second action sends the first at once", () => {
    mount();
    const a = action();
    const b = action({ message: "Member removed" });
    act(() => api.defer(a));
    act(() => api.defer(b));
    expect(a.commit).toHaveBeenCalledWith({ keepalive: false });
    expect(b.commit).not.toHaveBeenCalled();
    expect(screen.getByRole("status").textContent).toContain("Member removed");
  });

  it("leaving the page sends it with keepalive", () => {
    mount();
    const a = action();
    act(() => api.defer(a));
    act(() => { window.dispatchEvent(new Event("pagehide")) });
    expect(a.commit).toHaveBeenCalledWith({ keepalive: true });
    act(() => vi.advanceTimersByTime(60_000));
    expect(a.commit).toHaveBeenCalledTimes(1);
  });

  it("hiding the page sends it with keepalive", () => {
    mount();
    const a = action();
    act(() => api.defer(a));
    const vis = vi.spyOn(document, "visibilityState", "get").mockReturnValue("hidden");
    act(() => { document.dispatchEvent(new Event("visibilitychange")) });
    expect(a.commit).toHaveBeenCalledWith({ keepalive: true });
    vis.mockRestore();
  });

  it("unmounting sends what is waiting", () => {
    const { unmount } = mount();
    const a = action();
    act(() => api.defer(a));
    unmount();
    expect(a.commit).toHaveBeenCalledWith({ keepalive: true });
  });

  it("pauses while the pointer is on the bar", () => {
    mount();
    const a = action();
    act(() => api.defer(a));
    act(() => vi.advanceTimersByTime(3000));
    const bar = document.querySelector("[data-undo-bar]")!;
    fireEvent.pointerEnter(bar);
    act(() => vi.advanceTimersByTime(20_000));
    expect(a.commit).not.toHaveBeenCalled();
    fireEvent.pointerLeave(bar);
    act(() => vi.advanceTimersByTime(2999));
    expect(a.commit).not.toHaveBeenCalled();
    act(() => vi.advanceTimersByTime(1));
    expect(a.commit).toHaveBeenCalledTimes(1);
  });

  it("reports a failed request through onError", async () => {
    mount();
    const err = new Error("409");
    const a = action({ commit: vi.fn(() => Promise.reject(err)) });
    act(() => api.defer(a));
    await act(async () => { vi.advanceTimersByTime(6000) });
    expect(a.onError).toHaveBeenCalledWith(err);
    expect(a.onCommitted).not.toHaveBeenCalled();
  });

  it("reports a synchronous throw through onError", () => {
    mount();
    const err = new Error("boom");
    const a = action({ commit: vi.fn(() => { throw err }) });
    act(() => api.defer(a));
    act(() => vi.advanceTimersByTime(6000));
    expect(a.onError).toHaveBeenCalledWith(err);
  });

  it("flush sends what is waiting now", () => {
    mount();
    const a = action();
    act(() => api.defer(a));
    act(() => api.flush());
    expect(a.commit).toHaveBeenCalledWith({ keepalive: false });
  });

  it("honours a custom window", () => {
    mount(10_000);
    const a = action();
    act(() => api.defer(a));
    act(() => vi.advanceTimersByTime(9999));
    expect(a.commit).not.toHaveBeenCalled();
    act(() => vi.advanceTimersByTime(1));
    expect(a.commit).toHaveBeenCalled();
  });

  // jsdom does no layout, so these pin the classes that make the browser wrap.
  it("wraps a long message instead of cutting it, the check centred beside it", () => {
    mount();
    const message = "Ownership transferred to a teammate with a long name (3f2a9c1b)";
    act(() => api.defer(action({ message })));
    const text = screen.getByText(message);
    expect(text.className).not.toMatch(/\b(truncate|whitespace-nowrap|text-ellipsis|text-clip|overflow-hidden|line-clamp-\d+)\b/);
    // min-w-0 lets the text shrink to the bar; break-words breaks a word too
    // long for a line, so nothing pushes the bar wider.
    expect(text.className).toMatch(/\bmin-w-0\b/);
    expect(text.className).toMatch(/\bbreak-words\b/);
    // The check is centred on the lines, as Undo is on the bar: no offset.
    const status = screen.getByRole("status");
    expect(status.className).toMatch(/\bitems-center\b/);
    expect(status.className).not.toMatch(/\bitems-(start|end|baseline|stretch)\b/);
    expect(status.querySelector("svg")!.getAttribute("class")).not.toMatch(/(^|\s)-?m[tby]?-/);
  });

  it("keeps the bar's width, the Undo button and its drain", () => {
    mount();
    act(() => api.defer(action({ message: "Ownership transferred to a teammate with a long name (3f2a9c1b)" })));
    const bar = document.querySelector("[data-undo-bar]")!;
    expect(bar.className).toContain("w-[min(420px,calc(100vw-32px))]");
    const panel = bar.firstElementChild!;
    for (const c of ["items-center", "border", "facet-glass", "px-3", "py-2"]) expect(panel.classList).toContain(c);
    // Glass (0.1.3): the fill, the hairline's colour and the shadow are the class's. A utility kept beside it would
    // win in an app whose utilities load after facet.css, and the bar would be solid again.
    expect(panel.className).not.toMatch(/\b(bg-card|bg-popover|border-border|shadow-(sm|md|lg|xl|2xl))\b/);
    const button = screen.getByRole("button", { name: "Undo" });
    for (const c of ["h-8", "shrink-0", "bg-foreground", "text-background"]) expect(button.classList).toContain(c);
    const drain = button.querySelector<HTMLElement>(".facet-hold-drain")!;
    expect(drain.style.animationDuration).toBe("6000ms");
    expect(drain.style.animationPlayState).toBe("running");
  });

  it("draws the check in the app's primary colour, not green", () => {
    mount();
    act(() => api.defer(action()));
    const check = screen.getByRole("status").querySelector("svg")!.getAttribute("class")!;
    expect(check).toMatch(/\btext-primary\b/);
    expect(check).not.toMatch(/green/);
  });

  it("gives focus to Undo when the confirm left focus on the page", () => {
    mount();
    (document.activeElement as HTMLElement | null)?.blur();
    act(() => api.defer(action()));
    expect(document.activeElement).toBe(screen.getByRole("button", { name: "Undo" }));
  });

  it("throws a clear error outside the provider", () => {
    const spy = vi.spyOn(console, "error").mockImplementation(() => {});
    expect(() => render(<Grab />)).toThrow("useUndo must be used inside <UndoProvider>");
    spy.mockRestore();
  });
});
