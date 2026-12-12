import { describe, it, expect } from "vitest";
import { facetPreset } from "../src/index";

describe("facetPreset", () => {
  const radius = facetPreset.theme?.extend?.borderRadius as Record<string, string>;
  const colors = facetPreset.theme?.extend?.colors as Record<string, unknown>;

  it("forces every radius step to 0 except full", () => {
    for (const key of ["none", "sm", "DEFAULT", "md", "lg", "xl", "2xl", "3xl"]) {
      expect(radius[key]).toBe("0px");
    }
    expect(radius.full).toBe("9999px");
  });

  it("exposes the brand color and dark surfaces", () => {
    expect((colors.brand as Record<string, string>).DEFAULT).toBe("#FD5E0F");
    expect(colors.bg).toBe("#0a0a0a");
    expect(colors.surface).toBe("#0f0f0f");
  });

  it("registers the Facet font families and easing", () => {
    const fonts = facetPreset.theme?.extend?.fontFamily as Record<string, string[]>;
    expect(fonts.display).toContain("Geist");
    expect(fonts.display).toEqual(fonts.sans);
    const ease = facetPreset.theme?.extend?.transitionTimingFunction as Record<string, string>;
    expect(ease.apple).toBe("cubic-bezier(0.32, 0.72, 0, 1)");
  });
});
