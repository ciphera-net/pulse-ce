import { describe, it, expect, beforeEach, vi } from "vitest";
import { render, act } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { SidebarProvider, useSidebar } from "./SidebarContext";

function Probe() {
  const { collapsed, toggle, expand, collapse } = useSidebar();
  return (
    <div>
      <span data-testid="state">{collapsed ? "collapsed" : "expanded"}</span>
      <button onClick={toggle}>toggle</button>
      <button onClick={expand}>expand</button>
      <button onClick={collapse}>collapse</button>
      <input aria-label="field" />
    </div>
  );
}

describe("SidebarProvider", () => {
  beforeEach(() => localStorage.clear());

  it("starts from defaultCollapsed when nothing is stored", () => {
    const { getByTestId } = render(
      <SidebarProvider defaultCollapsed={false}>
        <Probe />
      </SidebarProvider>,
    );
    expect(getByTestId("state").textContent).toBe("expanded");
  });

  it("restores the stored value in preference to the default", () => {
    localStorage.setItem("k", "false");
    const { getByTestId } = render(
      <SidebarProvider storageKey="k" defaultCollapsed>
        <Probe />
      </SidebarProvider>,
    );
    expect(getByTestId("state").textContent).toBe("expanded");
  });

  it("persists under the given key on toggle", async () => {
    const { getByText, getByTestId } = render(
      <SidebarProvider storageKey="k" defaultCollapsed>
        <Probe />
      </SidebarProvider>,
    );
    await userEvent.click(getByText("toggle"));
    expect(getByTestId("state").textContent).toBe("expanded");
    expect(localStorage.getItem("k")).toBe("false");
  });

  it("expand and collapse are idempotent, not toggles", async () => {
    const { getByText, getByTestId } = render(
      <SidebarProvider storageKey="k">
        <Probe />
      </SidebarProvider>,
    );
    await userEvent.click(getByText("expand"));
    await userEvent.click(getByText("expand"));
    expect(getByTestId("state").textContent).toBe("expanded");
    await userEvent.click(getByText("collapse"));
    await userEvent.click(getByText("collapse"));
    expect(getByTestId("state").textContent).toBe("collapsed");
  });

  it("toggles on the shortcut key", () => {
    const { getByTestId } = render(
      <SidebarProvider storageKey="k" defaultCollapsed>
        <Probe />
      </SidebarProvider>,
    );
    act(() => {
      document.dispatchEvent(new KeyboardEvent("keydown", { key: "[", bubbles: true }));
    });
    expect(getByTestId("state").textContent).toBe("expanded");
  });

  it("ignores the shortcut while typing in a field", () => {
    const { getByLabelText, getByTestId } = render(
      <SidebarProvider storageKey="k" defaultCollapsed>
        <Probe />
      </SidebarProvider>,
    );
    const input = getByLabelText("field");
    input.focus();
    // Dispatched from the input so the listener sees it as the event target —
    // userEvent.keyboard treats "[" as a key-descriptor opener, not a literal.
    act(() => {
      input.dispatchEvent(new KeyboardEvent("keydown", { key: "[", bubbles: true }));
    });
    expect(getByTestId("state").textContent).toBe("collapsed");
  });

  it("ignores the shortcut while suspendShortcut returns true", () => {
    const { getByTestId } = render(
      <SidebarProvider storageKey="k" defaultCollapsed suspendShortcut={() => true}>
        <Probe />
      </SidebarProvider>,
    );
    act(() => {
      document.dispatchEvent(new KeyboardEvent("keydown", { key: "[", bubbles: true }));
    });
    expect(getByTestId("state").textContent).toBe("collapsed");
  });

  // ── regressions ────────────────────────────────────────────────────────

  it("survives localStorage access throwing, instead of taking the shell down", () => {
    const original = Object.getOwnPropertyDescriptor(window, "localStorage");
    Object.defineProperty(window, "localStorage", {
      configurable: true,
      get() {
        // Safari's "block all cookies" and sandboxed iframes throw on ACCESS,
        // not on the call — which is uncatchable from a useState initializer.
        throw new Error("SecurityError");
      },
    });
    try {
      const { getByTestId } = render(
        <SidebarProvider storageKey="k" defaultCollapsed>
          <Probe />
        </SidebarProvider>,
      );
      expect(getByTestId("state").textContent).toBe("collapsed");
    } finally {
      if (original) Object.defineProperty(window, "localStorage", original);
    }
  });

  it("keeps toggling for the session even when the write throws", async () => {
    const setItem = vi
      .spyOn(Storage.prototype, "setItem")
      .mockImplementation(() => {
        throw new Error("QuotaExceeded");
      });
    try {
      const { getByText, getByTestId } = render(
        <SidebarProvider storageKey="k" defaultCollapsed>
          <Probe />
        </SidebarProvider>,
      );
      await userEvent.click(getByText("toggle"));
      expect(getByTestId("state").textContent).toBe("expanded");
    } finally {
      setItem.mockRestore();
    }
  });

  it("installs no shortcut when toggleKey is null", () => {
    const { getByTestId } = render(
      <SidebarProvider storageKey="k" defaultCollapsed toggleKey={null}>
        <Probe />
      </SidebarProvider>,
    );
    act(() => {
      document.dispatchEvent(new KeyboardEvent("keydown", { key: "[", bubbles: true }));
    });
    expect(getByTestId("state").textContent).toBe("collapsed");
  });
});
