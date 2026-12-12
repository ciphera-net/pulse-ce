import "@testing-library/jest-dom/vitest";

// jsdom implements neither observer. Components that measure themselves —
// cmdk's list sizing, anything using Radix's presence machinery — throw on
// mount without them, which surfaces as an unrelated-looking ReferenceError
// rather than a failed assertion.
class NoopObserver {
  observe() {}
  unobserve() {}
  disconnect() {}
  takeRecords() {
    return [];
  }
}

if (typeof globalThis.ResizeObserver === "undefined") {
  globalThis.ResizeObserver = NoopObserver as unknown as typeof ResizeObserver;
}

if (typeof globalThis.IntersectionObserver === "undefined") {
  globalThis.IntersectionObserver = NoopObserver as unknown as typeof IntersectionObserver;
}

if (typeof Element !== "undefined" && !Element.prototype.scrollIntoView) {
  Element.prototype.scrollIntoView = function scrollIntoView() {};
}
