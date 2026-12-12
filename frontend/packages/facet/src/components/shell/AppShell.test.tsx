import { describe, it, expect, vi } from "vitest";
import { render } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { AppShell } from "./AppShell";

describe("AppShell", () => {
  it("exposes a focusable main landmark for skip links", () => {
    const { container } = render(<AppShell>content</AppShell>);
    const main = container.querySelector("main#main-content")!;
    expect(main).toBeTruthy();
    expect(main.getAttribute("tabindex")).toBe("-1");
  });

  it("uses dvh, not vh — a 100vh frame hides its last row under mobile browser chrome", () => {
    const { container } = render(<AppShell>c</AppShell>);
    const root = container.firstElementChild as HTMLElement;
    expect(root.className).toContain("h-[100dvh]");
    expect(root.className).not.toContain("h-screen");
  });

  it("renders the desktop rail only above md", () => {
    const { container } = render(<AppShell sidebar={<span>rail</span>}>c</AppShell>);
    const aside = container.querySelector("aside")!;
    expect(aside.className).toContain("hidden");
    expect(aside.className).toContain("md:flex");
  });

  it("omits the rail element entirely when there is no sidebar", () => {
    const { container } = render(<AppShell>c</AppShell>);
    expect(container.querySelector("aside")).toBeNull();
  });

  it("keeps the drawer out of the DOM until it is opened", () => {
    const { queryByText } = render(
      <AppShell sidebar={<span>rail</span>} mobileSidebar={<span>drawer</span>}>
        c
      </AppShell>,
    );
    expect(queryByText("drawer")).toBeNull();
  });

  it("renders the drawer when open and closes it from its own button", async () => {
    const onChange = vi.fn();
    const { getByText, getByLabelText } = render(
      <AppShell
        sidebar={<span>rail</span>}
        mobileSidebar={<span>drawer</span>}
        mobileOpen
        onMobileOpenChange={onChange}
      >
        c
      </AppShell>,
    );
    expect(getByText("drawer")).toBeTruthy();
    await userEvent.click(getByLabelText("Close navigation"));
    expect(onChange).toHaveBeenCalledWith(false);
  });

  it("falls back to the desktop sidebar for the drawer when no mobile variant is given", () => {
    const { getAllByText } = render(
      <AppShell sidebar={<span>rail</span>} mobileOpen onMobileOpenChange={() => {}}>
        c
      </AppShell>,
    );
    // Once in the desktop aside, once in the drawer.
    expect(getAllByText("rail")).toHaveLength(2);
  });

  it("does not open a drawer when there is no sidebar to put in it", () => {
    const { queryByLabelText } = render(
      <AppShell mobileOpen onMobileOpenChange={() => {}}>
        c
      </AppShell>,
    );
    expect(queryByLabelText("Close navigation")).toBeNull();
  });

  it("renders the top bar and mobile header slots", () => {
    const { getByText } = render(
      <AppShell topBar={<span>bar</span>} mobileHeader={<span>mh</span>}>
        c
      </AppShell>,
    );
    expect(getByText("bar")).toBeTruthy();
    expect(getByText("mh")).toBeTruthy();
  });

  // ── regressions ────────────────────────────────────────────────────────

  it("forces the fallback drawer full-width, never a collapsed icon strip", () => {
    const Rail = ({ fluid }: { fluid?: boolean }) => <span>{fluid ? "fluid" : "rail"}</span>;
    const { getByText } = render(
      <AppShell sidebar={<Rail />} mobileOpen onMobileOpenChange={() => {}}>
        c
      </AppShell>,
    );
    // Desktop copy stays a rail; the drawer copy is cloned with fluid on.
    expect(getByText("rail")).toBeTruthy();
    expect(getByText("fluid")).toBeTruthy();
  });

  it("presents the drawer as a modal dialog named by its heading", () => {
    const { getByRole } = render(
      <AppShell sidebar={<span>rail</span>} mobileOpen onMobileOpenChange={() => {}} mobileTitle="Menu">
        c
      </AppShell>,
    );
    const dialog = getByRole("dialog");
    expect(dialog.getAttribute("aria-modal")).toBe("true");
    expect(dialog).toHaveAccessibleName("Menu");
  });

  it("moves focus into the drawer on open, rather than leaving it behind the scrim", () => {
    const { getByLabelText } = render(
      <AppShell sidebar={<span>rail</span>} mobileOpen onMobileOpenChange={() => {}}>
        c
      </AppShell>,
    );
    expect(document.activeElement).toBe(getByLabelText("Close navigation"));
  });

  it("closes the drawer on Escape", async () => {
    const onChange = vi.fn();
    render(
      <AppShell sidebar={<span>rail</span>} mobileOpen onMobileOpenChange={onChange}>
        c
      </AppShell>,
    );
    await userEvent.keyboard("{Escape}");
    expect(onChange).toHaveBeenCalledWith(false);
  });

  it("does not listen for Escape while the drawer is shut", async () => {
    const onChange = vi.fn();
    render(
      <AppShell sidebar={<span>rail</span>} mobileOpen={false} onMobileOpenChange={onChange}>
        c
      </AppShell>,
    );
    await userEvent.keyboard("{Escape}");
    expect(onChange).not.toHaveBeenCalled();
  });

  it("owns the mobile header's breakpoint, so it cannot render beside the desktop bar", () => {
    const { getByText } = render(
      <AppShell topBar={<span>bar</span>} mobileHeader={<span>mh</span>}>
        c
      </AppShell>,
    );
    const wrapper = getByText("mh").parentElement!;
    expect(wrapper.className).toContain("md:hidden");
  });

  it("names the drawer, and lets the app rename it", () => {
    const { getByText } = render(
      <AppShell sidebar={<span>rail</span>} mobileOpen onMobileOpenChange={() => {}} mobileTitle="Menu">
        c
      </AppShell>,
    );
    expect(getByText("Menu")).toBeTruthy();
  });
});
