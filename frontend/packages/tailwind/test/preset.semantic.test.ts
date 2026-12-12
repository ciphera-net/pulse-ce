import { describe, it, expect } from "vitest";
import { facetPreset } from "../src/index";

describe("facetPreset semantic + brand-orange tokens", () => {
  const colors = facetPreset.theme?.extend?.colors as Record<string, unknown>;

  it("exposes shadcn semantic colors as alpha-capable CSS-var refs", () => {
    expect(colors.primary).toEqual({
      DEFAULT: "rgb(var(--primary) / <alpha-value>)",
      foreground: "rgb(var(--primary-foreground) / <alpha-value>)",
    });
    expect(colors.destructive).toEqual({
      DEFAULT: "rgb(var(--destructive) / <alpha-value>)",
      foreground: "rgb(var(--destructive-foreground) / <alpha-value>)",
    });
    expect(colors.border).toBe("rgb(var(--border) / <alpha-value>)");
    expect(colors.input).toBe("rgb(var(--input) / <alpha-value>)");
    expect(colors.ring).toBe("rgb(var(--ring) / <alpha-value>)");
    expect(colors.background).toBe("rgb(var(--background) / <alpha-value>)");
    expect(colors.foreground).toBe("rgb(var(--foreground) / <alpha-value>)");
  });

  it("maps card/popover/secondary/accent/muted with foregrounds", () => {
    for (const key of ["card", "popover", "secondary", "accent", "muted"]) {
      const v = colors[key] as Record<string, string>;
      expect(v.DEFAULT).toBe(`rgb(var(--${key}) / <alpha-value>)`);
      expect(v.foreground).toBe(`rgb(var(--${key}-foreground) / <alpha-value>)`);
    }
  });

  it("keeps the brand key and adds a literal brand-orange alias for ciphera-ui-derived components", () => {
    const brand = colors.brand as Record<string, unknown>;
    expect(brand.DEFAULT).toBe("#FD5E0F");
    const orange = brand.orange as Record<string, string>;
    expect(orange.DEFAULT).toBe("#FD5E0F");
    expect(orange.hover).toBe("#E54E00");
    expect(orange.button).toBe("#CC4C0C");
    expect(orange["button-hover"]).toBe("#B93F00");
  });

  it("exposes brand-ink as a themed, alpha-capable variable (orange as text)", () => {
    const brand = colors.brand as Record<string, unknown>;
    expect(brand.ink).toBe("rgb(var(--brand-ink) / <alpha-value>)");
  });

  it("still forces every radius step to 0 except full (regression)", () => {
    const radius = facetPreset.theme?.extend?.borderRadius as Record<string, string>;
    expect(radius.lg).toBe("0px");
    expect(radius.full).toBe("9999px");
  });
});
