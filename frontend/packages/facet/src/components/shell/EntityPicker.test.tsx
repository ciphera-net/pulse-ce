import { describe, it, expect, vi } from "vitest";
import { render, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { EntityPicker, type EntityPickerItem } from "./EntityPicker";

const items: EntityPickerItem[] = [
  { id: "a", label: "Alpha", sublabel: "alpha.example" },
  { id: "b", label: "Bravo", sublabel: "bravo.example" },
  { id: "c", label: "Charlie", sublabel: "charlie.test", keywords: "delta" },
];

describe("EntityPicker", () => {
  it("shows the active item's label on the trigger", () => {
    const { getByRole } = render(<EntityPicker items={items} activeId="b" onSelect={() => {}} />);
    expect(getByRole("button").textContent).toContain("Bravo");
  });

  it("falls back to the label when nothing is active", () => {
    const { getByRole } = render(
      <EntityPicker items={items} activeId={null} onSelect={() => {}} label="Pick a site" />,
    );
    expect(getByRole("button").textContent).toContain("Pick a site");
  });

  it("keeps the list closed until the trigger is used", () => {
    const { queryByRole } = render(<EntityPicker items={items} onSelect={() => {}} />);
    expect(queryByRole("listbox")).toBeNull();
  });

  it("reports its expanded state", async () => {
    const { getByRole } = render(<EntityPicker items={items} onSelect={() => {}} />);
    const trigger = getByRole("button");
    expect(trigger.getAttribute("aria-expanded")).toBe("false");
    await userEvent.click(trigger);
    expect(trigger.getAttribute("aria-expanded")).toBe("true");
  });

  it("selects an item and closes", async () => {
    const onSelect = vi.fn();
    const { getByRole, getByText, queryByRole } = render(
      <EntityPicker items={items} activeId="a" onSelect={onSelect} />,
    );
    await userEvent.click(getByRole("button"));
    await userEvent.click(getByText("Charlie"));
    expect(onSelect).toHaveBeenCalledWith("c");
    // The panel unmounts behind an exit animation, so this settles rather than
    // being true on the next tick.
    await waitFor(() => expect(queryByRole("listbox")).toBeNull());
  });

  it("marks the active option selected for assistive technology", async () => {
    const { getByRole, getAllByRole } = render(
      <EntityPicker items={items} activeId="b" onSelect={() => {}} />,
    );
    await userEvent.click(getByRole("button"));
    const selected = getAllByRole("option").filter(
      (o) => o.getAttribute("aria-selected") === "true",
    );
    expect(selected).toHaveLength(1);
    expect(selected[0]!.textContent).toContain("Bravo");
  });

  it("hides the search field for a short list and shows it when asked", async () => {
    const { getByRole, queryByPlaceholderText, rerender } = render(
      <EntityPicker items={items} onSelect={() => {}} searchPlaceholder="Find" />,
    );
    await userEvent.click(getByRole("button"));
    expect(queryByPlaceholderText("Find")).toBeNull();
    rerender(
      <EntityPicker items={items} onSelect={() => {}} searchPlaceholder="Find" searchable />,
    );
    expect(queryByPlaceholderText("Find")).toBeTruthy();
  });

  it("filters on label, sublabel and hidden keywords", async () => {
    const { getByRole, getByPlaceholderText, queryByText } = render(
      <EntityPicker items={items} onSelect={() => {}} searchable searchPlaceholder="Find" />,
    );
    await userEvent.click(getByRole("button"));
    const field = getByPlaceholderText("Find");

    await userEvent.type(field, "brav");
    expect(queryByText("Bravo")).toBeTruthy();
    expect(queryByText("Alpha")).toBeNull();

    await userEvent.clear(field);
    await userEvent.type(field, "charlie.test");
    expect(queryByText("Charlie")).toBeTruthy();

    await userEvent.clear(field);
    // `delta` appears nowhere on screen — it must still match Charlie.
    await userEvent.type(field, "delta");
    expect(queryByText("Charlie")).toBeTruthy();
    expect(queryByText("Alpha")).toBeNull();
  });

  it("says so when nothing matches", async () => {
    const { getByRole, getByPlaceholderText, getByText } = render(
      <EntityPicker
        items={items}
        onSelect={() => {}}
        searchable
        searchPlaceholder="Find"
        emptyLabel="Nothing here"
      />,
    );
    await userEvent.click(getByRole("button"));
    await userEvent.type(getByPlaceholderText("Find"), "zzzz");
    expect(getByText("Nothing here")).toBeTruthy();
  });

  // ── regressions ────────────────────────────────────────────────────────

  it("closes on Escape even when the list is too short to show a search field", async () => {
    const { getByRole, queryByRole, queryByPlaceholderText } = render(
      <EntityPicker items={items} activeId="a" onSelect={() => {}} searchPlaceholder="Find" />,
    );
    await userEvent.click(getByRole("button"));
    // Three items — below the searchable threshold, so no input exists.
    expect(queryByPlaceholderText("Find")).toBeNull();
    await userEvent.keyboard("{Escape}");
    await waitFor(() => expect(queryByRole("listbox")).toBeNull());
  });

  it("returns focus to the trigger after Escape", async () => {
    const { getByRole } = render(<EntityPicker items={items} activeId="a" onSelect={() => {}} />);
    const trigger = getByRole("button");
    await userEvent.click(trigger);
    await userEvent.keyboard("{Escape}");
    await waitFor(() => expect(document.activeElement).toBe(trigger));
  });

  it("lets the visible entity name BE the accessible name", () => {
    const { getByRole } = render(<EntityPicker items={items} activeId="b" onSelect={() => {}} />);
    // Not "Switch" — voice control must be able to target what it can see.
    expect(getByRole("button")).toHaveAccessibleName("Bravo");
  });

  it("falls back to the label for its accessible name when nothing is active", () => {
    const { getByRole } = render(
      <EntityPicker items={items} activeId={null} onSelect={() => {}} label="Pick a site" />,
    );
    expect(getByRole("button")).toHaveAccessibleName(/Pick a site/);
  });

  it("renders a footer and closes when it is used", async () => {
    const { getByRole, getByText, queryByRole } = render(
      <EntityPicker items={items} onSelect={() => {}} footer={<button>Add new</button>} />,
    );
    await userEvent.click(getByRole("button", { name: "Switch" }));
    await userEvent.click(getByText("Add new"));
    await waitFor(() => expect(queryByRole("listbox")).toBeNull());
  });
});
