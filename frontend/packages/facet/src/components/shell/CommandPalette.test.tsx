import { describe, it, expect, vi } from "vitest";
import { render } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { CommandPalette, type CommandPaletteGroup } from "./CommandPalette";

function groups(onSelect = vi.fn()): CommandPaletteGroup[] {
  return [
    {
      heading: "Pages",
      items: [
        { id: "dash", label: "Dashboard", onSelect, shortcut: "g d" },
        { id: "funnels", label: "Funnels", onSelect },
      ],
    },
    {
      heading: "Sites",
      items: [{ id: "alpha", label: "Alpha", onSelect, trailing: "alpha.example", keywords: "zeta" }],
    },
    { heading: "Empty", items: [] },
  ];
}

describe("CommandPalette", () => {
  it("renders nothing while closed", () => {
    const { queryByText } = render(
      <CommandPalette open={false} onOpenChange={() => {}} groups={groups()} />,
    );
    expect(queryByText("Dashboard")).toBeNull();
  });

  it("renders every non-empty group when open", () => {
    const { getByText, queryByText } = render(
      <CommandPalette open onOpenChange={() => {}} groups={groups()} />,
    );
    expect(getByText("Pages")).toBeTruthy();
    expect(getByText("Sites")).toBeTruthy();
    expect(getByText("Dashboard")).toBeTruthy();
    // A group with no items must not leave a stray heading behind.
    expect(queryByText("Empty")).toBeNull();
  });

  it("runs the action and closes on select", async () => {
    const onSelect = vi.fn();
    const onOpenChange = vi.fn();
    const { getByText } = render(
      <CommandPalette open onOpenChange={onOpenChange} groups={groups(onSelect)} />,
    );
    await userEvent.click(getByText("Funnels"));
    expect(onSelect).toHaveBeenCalledOnce();
    expect(onOpenChange).toHaveBeenCalledWith(false);
  });

  // Once there is a query the label is split into per-character spans to show
  // WHICH characters matched, so it can no longer be found as one text node —
  // read the options instead.
  const optionLabels = (el: HTMLElement) =>
    [...el.querySelectorAll('[role="option"]')].map((o) => o.textContent ?? "");

  it("filters as you type", async () => {
    const { getByRole, baseElement } = render(
      <CommandPalette open onOpenChange={() => {}} groups={groups()} />,
    );
    await userEvent.type(getByRole("combobox"), "funn");
    const labels = optionLabels(baseElement as HTMLElement);
    expect(labels.some((l) => l.includes("Funnels"))).toBe(true);
    expect(labels.some((l) => l.includes("Dashboard"))).toBe(false);
  });

  it("matches hidden keywords that are never rendered", async () => {
    const { getByRole, baseElement } = render(
      <CommandPalette open onOpenChange={() => {}} groups={groups()} />,
    );
    await userEvent.type(getByRole("combobox"), "zeta");
    const labels = optionLabels(baseElement as HTMLElement);
    expect(labels.some((l) => l.includes("Alpha"))).toBe(true);
    expect(labels.some((l) => l.includes("Dashboard"))).toBe(false);
    // The matched term itself is never shown.
    expect((baseElement as HTMLElement).textContent).not.toContain("zeta");
  });

  it("shows the empty message when nothing matches", async () => {
    const { getByRole, getByText } = render(
      <CommandPalette open onOpenChange={() => {}} groups={groups()} emptyLabel="No results found." />,
    );
    await userEvent.type(getByRole("combobox"), "qqqq");
    expect(getByText("No results found.")).toBeTruthy();
  });

  it("renders key hints and trailing text", () => {
    // The dialog is portalled to document.body, so `container` is empty here —
    // baseElement is the one that sees it.
    const { baseElement, getByText } = render(
      <CommandPalette open onOpenChange={() => {}} groups={groups()} />,
    );
    const kbds = [...baseElement.querySelectorAll("kbd")].map((k) => k.textContent);
    expect(kbds).toContain("g");
    expect(kbds).toContain("d");
    expect(getByText("alpha.example")).toBeTruthy();
  });

  // ── regressions ────────────────────────────────────────────────────────

  it("keeps same-labelled items in different groups distinct and separately selectable", async () => {
    const pageSettings = vi.fn();
    const siteSettings = vi.fn();
    const collide: CommandPaletteGroup[] = [
      { heading: "Pages", items: [{ id: "page-settings", label: "Settings", onSelect: pageSettings }] },
      { heading: "Sites", items: [{ id: "site-settings", label: "Settings", onSelect: siteSettings }] },
    ];
    const { baseElement, getAllByRole } = render(
      <CommandPalette open onOpenChange={() => {}} groups={collide} />,
    );

    // cmdk resolves the highlighted item by comparing values, so a shared value
    // makes both read as selected and Enter always fires the first.
    const values = [...baseElement.querySelectorAll("[cmdk-item]")].map((n) =>
      n.getAttribute("data-value"),
    );
    expect(new Set(values).size).toBe(2);
    const selected = getAllByRole("option").filter(
      (o) => o.getAttribute("aria-selected") === "true",
    );
    expect(selected.length).toBeLessThanOrEqual(1);

    // The second one is reachable and fires its OWN action.
    await userEvent.click(getAllByRole("option")[1]!);
    expect(siteSettings).toHaveBeenCalledOnce();
    expect(pageSettings).not.toHaveBeenCalled();
  });

  it("still matches on the label even though the id is the match value", async () => {
    const { getByRole, baseElement } = render(
      <CommandPalette open onOpenChange={() => {}} groups={groups()} />,
    );
    await userEvent.type(getByRole("combobox"), "dash");
    const labels = [...baseElement.querySelectorAll('[role="option"]')].map((o) => o.textContent ?? "");
    expect(labels.some((l) => l.includes("Dashboard"))).toBe(true);
    expect(labels.some((l) => l.includes("Funnels"))).toBe(false);
  });

  it("clears the query when the app closes it programmatically, not only via its own handler", async () => {
    const { getByRole, rerender } = render(
      <CommandPalette open onOpenChange={() => {}} groups={groups()} />,
    );
    await userEvent.type(getByRole("combobox"), "funn");
    expect((getByRole("combobox") as HTMLInputElement).value).toBe("funn");
    // The consumer closes it itself — e.g. an effect on pathname change.
    rerender(<CommandPalette open={false} onOpenChange={() => {}} groups={groups()} />);
    rerender(<CommandPalette open onOpenChange={() => {}} groups={groups()} />);
    expect((getByRole("combobox") as HTMLInputElement).value).toBe("");
  });

  it("uses the first placeholder when only one is supplied", () => {
    const { getByPlaceholderText } = render(
      <CommandPalette open onOpenChange={() => {}} groups={groups()} placeholders={["Just one"]} />,
    );
    expect(getByPlaceholderText("Just one")).toBeTruthy();
  });

  // 🔴 The regression this exists to catch, and it is not cosmetic.
  //
  // cmdk's Dialog puts `contentClassName` on the Radix Content — the element it
  // tags [cmdk-dialog] — and SPREADS the rest, `className` included, onto the
  // inner Command root. Passing the panel styling as `className` therefore left
  // [cmdk-dialog] with an empty class while an inner div held `position: fixed`.
  //
  // facet.css animates [cmdk-dialog]'s transform, and a transform makes an
  // element the CONTAINING BLOCK for its position:fixed descendants — so the
  // panel resolved against that wrapper instead of the viewport, flew in from
  // the document corner, and snapped when the animation ended. Asserting the
  // classes land here is what keeps the animated element and the positioned
  // element the same element.
  it("puts the positioned panel on [cmdk-dialog] — the element facet.css animates", () => {
    const { baseElement } = render(
      <CommandPalette open onOpenChange={() => {}} groups={groups()} />,
    );
    const dialog = baseElement.querySelector("[cmdk-dialog]") as HTMLElement;
    expect(dialog).toBeTruthy();

    // It is the fixed, centred panel itself.
    for (const cls of ["fixed", "left-1/2", "top-1/2", "-translate-x-1/2", "-translate-y-1/2"]) {
      expect(dialog.className.split(/\s+/)).toContain(cls);
    }

    // And nothing inside it is separately fixed — that descendant is exactly
    // what an animated ancestor transform would capture.
    const fixedInside = [...dialog.querySelectorAll<HTMLElement>("*")].filter((n) =>
      n.className && typeof n.className === "string"
        ? n.className.split(/\s+/).includes("fixed")
        : false,
    );
    expect(fixedInside).toHaveLength(0);
  });

  it("forwards a consumer className to the panel rather than swallowing it", () => {
    const { baseElement } = render(
      <CommandPalette open onOpenChange={() => {}} groups={groups()} className="ring-2" />,
    );
    const dialog = baseElement.querySelector("[cmdk-dialog]") as HTMLElement;
    expect(dialog.className.split(/\s+/)).toContain("ring-2");
  });
});
