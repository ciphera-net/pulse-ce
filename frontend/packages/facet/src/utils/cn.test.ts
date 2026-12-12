import { describe, it, expect } from "vitest";
import { cn } from "./cn";

describe("cn", () => {
  it("joins truthy class values", () => {
    expect(cn("a", false, "b", null, undefined, "c")).toBe("a b c");
  });
  it("dedupes conflicting tailwind classes (last wins)", () => {
    expect(cn("rounded-lg", "rounded-none")).toBe("rounded-none");
    expect(cn("p-2", "p-4")).toBe("p-4");
  });
});
