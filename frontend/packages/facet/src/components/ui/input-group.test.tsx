import { describe, it, expect } from "vitest";
import { render } from "@testing-library/react";
import { InputGroup, InputGroupAddon, InputGroupInput, InputGroupButton } from "./input-group";

describe("InputGroup", () => {
  it("wrapper is sharp and unshadowed", () => {
    const { getByRole } = render(
      <InputGroup>
        <InputGroupInput aria-label="email" />
      </InputGroup>
    );
    const group = getByRole("group");
    expect(group.className).toContain("rounded-none");
    expect(group.className).not.toContain("shadow");
  });

  it("input control strips its own chrome and stays a direct flex child", () => {
    const { getByLabelText } = render(
      <InputGroup>
        <InputGroupInput aria-label="email" />
      </InputGroup>
    );
    const input = getByLabelText("email");
    expect(input.className).toContain("border-0");
    expect(input.className).toContain("rounded-none");
  });

  it("draws the input bare, as the group's own child (its has-[>input] and [&>input] rules need it there)", () => {
    const { getByLabelText, getByRole } = render(
      <InputGroup>
        <InputGroupInput aria-label="email" />
      </InputGroup>
    );
    const input = getByLabelText("email");
    expect(input.parentElement).toBe(getByRole("group"));
    expect(input).toHaveAttribute("data-slot", "input-group-control");
    expect(input.className).toContain("flex-1");
    expect(input.className).toContain("border-input");
  });

  it("addon button renders sharp", () => {
    const { getByRole } = render(
      <InputGroup>
        <InputGroupInput aria-label="q" />
        <InputGroupAddon align="inline-end">
          <InputGroupButton>Go</InputGroupButton>
        </InputGroupAddon>
      </InputGroup>
    );
    expect(getByRole("button").className).toContain("rounded-none");
  });
});
