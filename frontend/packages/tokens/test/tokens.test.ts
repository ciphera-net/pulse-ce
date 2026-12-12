import { describe, it, expect } from "vitest";
import { tokens } from "../src/index";

describe("facet tokens", () => {
  it("is sharp: every radius step is 0 except full", () => {
    expect(tokens.radius.DEFAULT).toBe("0px");
    expect(tokens.radius.sm).toBe("0px");
    expect(tokens.radius.lg).toBe("0px");
    expect(tokens.radius.full).toBe("9999px");
  });

  it("keeps the brand orange and its scale", () => {
    expect(tokens.color.brand.DEFAULT).toBe("#FD5E0F");
    expect(tokens.color.brand.hover).toBe("#E54E00");
    expect(tokens.color.brand.button).toBe("#CC4C0C");
    expect(tokens.color.brand.buttonHover).toBe("#B93F00");
  });

  it("uses dark surfaces and hairline lines", () => {
    expect(tokens.color.bg).toBe("#0a0a0a");
    expect(tokens.color.surface).toBe("#0f0f0f");
    expect(tokens.color.line.DEFAULT).toBe("#1c1c1c");
  });

  it("defines the Facet type families (one-family system: display aliases sans)", () => {
    expect(tokens.font.sans[0]).toBe("Geist");
    expect(tokens.font.display).toEqual(tokens.font.sans);
    expect(tokens.font.mono[0]).toContain("JetBrains Mono");
  });

  it("carries the single motion easing curve", () => {
    expect(tokens.motion.ease.apple).toBe("cubic-bezier(0.32, 0.72, 0, 1)");
    expect(tokens.motion.duration.base).toBe("250ms");
  });
});
