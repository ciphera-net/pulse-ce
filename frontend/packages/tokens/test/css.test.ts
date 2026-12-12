import { describe, it, expect } from "vitest";
import { toCssVariables } from "../src/index";

describe("toCssVariables", () => {
  const css = toCssVariables();

  it("wraps output in a :root block", () => {
    expect(css.startsWith(":root {")).toBe(true);
    expect(css.trim().endsWith("}")).toBe(true);
  });

  it("emits the sharp radius and circle escape hatch", () => {
    expect(css).toContain("--facet-radius: 0px;");
    expect(css).toContain("--facet-radius-full: 9999px;");
  });

  it("emits brand, surface, and motion variables", () => {
    expect(css).toContain("--facet-brand: #FD5E0F;");
    expect(css).toContain("--facet-brand-button: #CC4C0C;");
    expect(css).toContain("--facet-brand-button-hover: #B93F00;");
    expect(css).toContain("--facet-bg: #0a0a0a;");
    expect(css).toContain("--facet-ease-apple: cubic-bezier(0.32, 0.72, 0, 1);");
    expect(css).toContain("--facet-duration-base: 250ms;");
  });

  it("drift guard: emits exactly the expected number of CSS variables", () => {
    // Increment this when a token is intentionally added to toCssVariables().
    // fontSize tuples and redundant 0px radius steps are intentionally excluded.
    const count = (css.match(/--facet-[a-z-]+:/g) ?? []).length;
    expect(count).toBe(25);
  });
});
