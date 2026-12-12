import * as React from "react";
import { describe, it, expect } from "vitest";
import { render } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { Input, type InputProps } from "./input";
import { Textarea } from "./textarea";

describe("Input", () => {
  it("renders a sharp input in a plain full-width wrapper when no icon/error", () => {
    const { getByRole, container } = render(<Input placeholder="email" />);
    const input = getByRole("textbox");
    expect(input.className).toContain("rounded-none");
    expect(input.className).toContain("border-input");
    expect(input.className).not.toContain("shadow");
    // The wrapper is always drawn (so the field never changes element), and bare it is a plain block: not
    // positioned, so it changes nothing around the field.
    const wrapper = container.firstChild as HTMLElement;
    expect(wrapper.tagName).toBe("DIV");
    expect(wrapper.className).toBe("w-full");
    expect(wrapper.children).toHaveLength(1);
    expect(wrapper.firstChild).toBe(input);
  });

  it("wraps and marks invalid when error is set", () => {
    const { getByRole, getByText, container } = render(<Input error="Required" />);
    const input = getByRole("textbox");
    expect(input).toHaveAttribute("aria-invalid", "true");
    expect(input.className).toContain("border-destructive");
    expect(getByText("Required")).toHaveClass("text-destructive");
    expect((container.firstChild as HTMLElement).className).toBe("relative w-full");
  });

  it("draws the error line under the field and links it to the field", () => {
    const { getByRole, getByText } = render(
      <Input id="site-name" aria-describedby="site-name-hint" error="Give the site a name." />
    );
    const line = getByText("Give the site a name.");
    expect(line.tagName).toBe("P");
    expect(line.id).toBe("site-name-error");
    expect(line.className).toBe("ml-1 mt-1 text-xs font-medium text-destructive");
    expect(line.previousElementSibling).toBe(getByRole("textbox"));
    expect(getByRole("textbox")).toHaveAttribute("aria-describedby", "site-name-hint site-name-error");
  });

  it("renders an icon and pads the field", () => {
    const { getByRole, getByTestId, container } = render(<Input icon={<svg data-testid="ic" />} />);
    expect(getByRole("textbox").className).toContain("pl-11");
    expect((container.firstChild as HTMLElement).className).toBe("relative w-full");
    expect(getByTestId("ic").parentElement!.className).toBe(
      "pointer-events-none absolute left-3.5 top-1/2 -translate-y-1/2 text-muted-foreground"
    );
  });

  it("uses the house motion curve for its color transitions", () => {
    const { getByRole } = render(<Input placeholder="email" />);
    const input = getByRole("textbox");
    expect(input.className).toContain("duration-fast");
    expect(input.className).toContain("ease-apple");
    expect(input.className).not.toContain("duration-200");
    expect(input.className).not.toContain("ease-in-out");
  });
});

// When the error line or the icon came or went, Input used to return another tree (a bare <input>, or one inside
// a wrapper), so React drew a new <input> and the focus, the caret and an uncontrolled field's text were lost.
describe("Input keeps its field when the error line or the icon comes or goes", () => {
  const looks: Record<string, Pick<InputProps, "error" | "icon">> = {
    bare: {},
    "an error line": { error: "Required" },
    "an icon": { icon: <svg data-testid="ic" /> },
    "an icon and an error line": { error: "Required", icon: <svg data-testid="ic" /> },
  };
  const names = Object.keys(looks);

  for (const from of names) {
    for (const to of names) {
      if (from === to) continue;
      it(`from ${from} to ${to}: the same <input> keeps the focus, the caret and the text`, () => {
        const { getByRole, rerender } = render(<Input aria-label="Name" defaultValue="Ciphera" {...looks[from]} />);
        const field = getByRole("textbox") as HTMLInputElement;
        field.focus();
        field.value = "Ciphera site";
        field.setSelectionRange(3, 3);
        expect(document.activeElement).toBe(field);

        rerender(<Input aria-label="Name" defaultValue="Ciphera" {...looks[to]} />);

        expect(getByRole("textbox")).toBe(field);
        expect(field.isConnected).toBe(true);
        expect(document.activeElement).toBe(field);
        expect(field.value).toBe("Ciphera site");
        expect(field.selectionStart).toBe(3);
      });
    }
  }

  it("takes every keystroke while the error line comes and goes during typing", async () => {
    // An error line that shows on every odd length, as a check that answers each keystroke would.
    function Field() {
      const [value, setValue] = React.useState("");
      return (
        <Input
          aria-label="Name"
          value={value}
          onChange={(e) => setValue(e.target.value)}
          error={value.length % 2 === 1 ? "Keep typing" : undefined}
        />
      );
    }
    const user = userEvent.setup();
    const { getByRole } = render(<Field />);
    const field = getByRole("textbox");
    await user.click(field);
    await user.keyboard("pulse");
    expect(getByRole("textbox")).toBe(field);
    expect(document.activeElement).toBe(field);
    expect(field).toHaveValue("pulse");
  });
});

describe("Textarea", () => {
  it("is sharp and unshadowed", () => {
    const { getByRole } = render(<Textarea />);
    const ta = getByRole("textbox");
    expect(ta.className).toContain("rounded-none");
    expect(ta.className).not.toContain("shadow");
  });

  it("uses the house motion curve for its color transitions", () => {
    const { getByRole } = render(<Textarea />);
    const ta = getByRole("textbox");
    expect(ta.className).toContain("duration-fast");
    expect(ta.className).toContain("ease-apple");
    expect(ta.className).not.toContain("duration-200");
    expect(ta.className).not.toContain("ease-in-out");
  });
});
