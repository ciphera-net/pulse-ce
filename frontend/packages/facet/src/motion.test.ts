import { describe, it, expect } from "vitest";
import { EASE_APPLE, DURATION_BASE, SPRING, TIMING } from "./motion";

describe("motion constants", () => {
  it("carries the single Apple easing curve and base duration (seconds)", () => {
    expect(EASE_APPLE).toEqual([0.32, 0.72, 0, 1]);
    expect(DURATION_BASE).toBe(0.25);
  });
  it("defines the one shared spring", () => {
    expect(SPRING).toEqual({ type: "spring", stiffness: 400, damping: 35 });
  });
  it("defines a default tween", () => {
    expect(TIMING).toEqual({ duration: 0.25, ease: [0.32, 0.72, 0, 1] });
  });
});
