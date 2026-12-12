import { describe, it, expect, vi, beforeAll, afterAll } from "vitest";
import * as React from "react";
import { act, render } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { Switcher } from "./Switcher";

const options = [
  { value: "referrers", label: "Referrers" },
  { value: "channels", label: "Channels" },
  { value: "campaigns", label: "Campaigns" },
];

// jsdom has no layout: every offset is 0, which would make the thumb sit at
// x=0 for every selection and prove nothing. Give each segment a deterministic
// box from its position among its siblings (the thumb is child 0 of the track).
const SEG_W = 80;
const SEG_GAP = 2;
let restore: (() => void) | undefined;
beforeAll(() => {
  const proto = HTMLElement.prototype;
  const orig = {
    left: Object.getOwnPropertyDescriptor(proto, "offsetLeft"),
    top: Object.getOwnPropertyDescriptor(proto, "offsetTop"),
    width: Object.getOwnPropertyDescriptor(proto, "offsetWidth"),
    height: Object.getOwnPropertyDescriptor(proto, "offsetHeight"),
  };
  const segIndex = (el: HTMLElement) => {
    if (el.getAttribute("role") !== "radio") return -1;
    const siblings = Array.from(el.parentElement?.children ?? []).filter((c) => c.getAttribute("role") === "radio");
    return siblings.indexOf(el);
  };
  Object.defineProperty(proto, "offsetLeft", { configurable: true, get() { const i = segIndex(this); return i < 0 ? 0 : 2 + i * (SEG_W + SEG_GAP); } });
  Object.defineProperty(proto, "offsetTop", { configurable: true, get() { return segIndex(this) < 0 ? 0 : 2; } });
  Object.defineProperty(proto, "offsetWidth", { configurable: true, get() { return segIndex(this) < 0 ? 0 : SEG_W; } });
  Object.defineProperty(proto, "offsetHeight", { configurable: true, get() { return segIndex(this) < 0 ? 0 : 28; } });
  restore = () => {
    for (const [k, d] of Object.entries({ offsetLeft: orig.left, offsetTop: orig.top, offsetWidth: orig.width, offsetHeight: orig.height })) {
      if (d) Object.defineProperty(proto, k, d);
      else delete (proto as unknown as Record<string, unknown>)[k];
    }
  };
});
afterAll(() => restore?.());

const thumbOf = (container: HTMLElement) => container.querySelector("[data-facet-switcher-thumb]") as HTMLElement;

describe("Switcher", () => {
  it("is a sharp radiogroup whose ONE selected surface is the neutral thumb — never the segment, never orange", () => {
    const { container, getByRole, getAllByRole } = render(
      <Switcher options={options} value="channels" onChange={() => {}} aria-label="Referrers view" />
    );
    const group = getByRole("radiogroup");
    expect(group.className).toContain("rounded-none");
    expect(group.className).toContain("bg-secondary");

    const thumb = thumbOf(container);
    expect(thumb).toBeTruthy();
    expect(thumb.getAttribute("aria-hidden")).toBe("true");
    // C0 · Neutral (owner, 06-09-2026): the surface is bg-accent with a hairline.
    expect(thumb.className).toContain("bg-accent");
    expect(thumb.className).toContain("border-border");
    expect(thumb.className).not.toContain("brand-orange");
    expect(thumb.className).not.toContain("bg-primary");

    const radios = getAllByRole("radio");
    expect(radios).toHaveLength(3);
    const selected = radios[1]!;
    expect(selected).toHaveAttribute("aria-checked", "true");
    // The segment paints NO surface of its own — that is the thumb's job.
    expect(selected.className).not.toContain("bg-accent");
    expect(selected.className).toContain("text-foreground");
    expect(selected.className).not.toContain("brand-orange");
    // Exactly one surface in the whole control.
    expect(container.querySelectorAll(".bg-accent")).toHaveLength(1);
  });

  it("places the thumb over the selected segment, and moves it when the value changes", () => {
    function Controlled({ v }: { v: string }) {
      return <Switcher options={options} value={v} onChange={() => {}} aria-label="Referrers view" />;
    }
    const { container, rerender } = render(<Controlled v="referrers" />);
    const thumb = thumbOf(container);
    expect(thumb.style.transform).toBe("translateX(2px) translateY(2px)");
    expect(thumb.style.width).toBe(`${SEG_W}px`);

    rerender(<Controlled v="campaigns" />);
    expect(thumbOf(container).style.transform).toBe(`translateX(${2 + 2 * (SEG_W + SEG_GAP)}px) translateY(2px)`);
  });

  it("does not animate the first placement, then glides on duration-base / ease-apple and cuts under reduced motion", async () => {
    const { container } = render(
      <Switcher options={options} value="referrers" onChange={() => {}} aria-label="Referrers view" />
    );
    const thumb = thumbOf(container);
    // First paint: no transition class — a thumb sliding in from x=0 on mount is a glitch.
    expect(thumb.className).not.toContain("transition-[transform,width]");
    expect(thumb.hasAttribute("data-settled")).toBe(false);
    // After a frame the glide is armed.
    await act(async () => {
      await new Promise((r) => requestAnimationFrame(() => r(undefined)));
    });
    const settled = thumbOf(container);
    expect(settled.hasAttribute("data-settled")).toBe(true);
    expect(settled.className).toContain("transition-[transform,width]");
    expect(settled.className).toContain("duration-base");
    expect(settled.className).toContain("ease-apple");
    expect(settled.className).toContain("motion-reduce:transition-none");
  });

  it("tone=solid paints the brand-orange thumb with the dark label; the default stays neutral", () => {
    const solid = render(
      <Switcher options={options} value="channels" onChange={() => {}} tone="solid" aria-label="Referrers view" />
    );
    const thumb = thumbOf(solid.container);
    expect(thumb.getAttribute("data-tone")).toBe("solid");
    expect(thumb.className).toContain("bg-primary");
    expect(thumb.className).not.toContain("bg-accent");
    const selected = solid.getAllByRole("radio")[1]!;
    expect(selected.className).toContain("text-primary-foreground");
    solid.unmount();

    const neutral = render(
      <Switcher options={options} value="channels" onChange={() => {}} aria-label="Referrers view" />
    );
    expect(thumbOf(neutral.container).getAttribute("data-tone")).toBe("neutral");
    expect(thumbOf(neutral.container).className).toContain("bg-accent");
    expect(neutral.getAllByRole("radio")[1]!.className).not.toContain("text-primary-foreground");
  });

  it("hides the thumb when the value matches no option", () => {
    const { container } = render(
      <Switcher options={options} value="nope" onChange={() => {}} aria-label="Referrers view" />
    );
    const thumb = thumbOf(container);
    expect(thumb.style.width).toBe("0px");
    expect(thumb.style.opacity).toBe("0");
  });

  it("uses a roving tabindex — only the selected segment is tabbable", () => {
    const { getAllByRole } = render(
      <Switcher options={options} value="channels" onChange={() => {}} aria-label="Referrers view" />
    );
    const [a, b, c] = getAllByRole("radio");
    expect(a).toHaveAttribute("tabindex", "-1");
    expect(b).toHaveAttribute("tabindex", "0");
    expect(c).toHaveAttribute("tabindex", "-1");
  });

  it("fires onChange with the clicked segment's value", async () => {
    const onChange = vi.fn();
    const { getByRole } = render(
      <Switcher options={options} value="referrers" onChange={onChange} aria-label="Referrers view" />
    );
    await userEvent.click(getByRole("radio", { name: "Campaigns" }));
    expect(onChange).toHaveBeenCalledWith("campaigns");
  });

  it("moves selection with arrows (wrapping) and follows focus; Home/End jump to the ends", async () => {
    function Controlled() {
      const [v, setV] = React.useState("referrers");
      return <Switcher options={options} value={v} onChange={setV} aria-label="Referrers view" />;
    }
    const { getAllByRole } = render(<Controlled />);
    const [a, b, c] = getAllByRole("radio");

    a!.focus();
    await userEvent.keyboard("{ArrowRight}");
    expect(b).toHaveAttribute("aria-checked", "true");
    expect(b).toHaveFocus();
    await userEvent.keyboard("{ArrowRight}");
    expect(c).toHaveAttribute("aria-checked", "true");
    await userEvent.keyboard("{ArrowRight}");
    expect(a).toHaveAttribute("aria-checked", "true"); // wraps
    await userEvent.keyboard("{ArrowLeft}");
    expect(c).toHaveAttribute("aria-checked", "true"); // wraps back
    await userEvent.keyboard("{Home}");
    expect(a).toHaveAttribute("aria-checked", "true");
    await userEvent.keyboard("{End}");
    expect(c).toHaveAttribute("aria-checked", "true");
    expect(c).toHaveFocus();
  });

  it("is inert when disabled — no onChange via click, radios disabled, group aria-disabled", async () => {
    const onChange = vi.fn();
    const { getByRole, getAllByRole } = render(
      <Switcher options={options} value="referrers" onChange={onChange} disabled aria-label="Referrers view" />
    );
    getAllByRole("radio").forEach((r) => expect(r).toBeDisabled());
    await userEvent.click(getByRole("radio", { name: "Channels" }));
    expect(onChange).not.toHaveBeenCalled();
    expect(getByRole("radiogroup")).toHaveAttribute("aria-disabled", "true");
  });

  it("applies the sm size to every segment", () => {
    const { getAllByRole } = render(
      <Switcher options={options} value="referrers" onChange={() => {}} size="sm" aria-label="Referrers view" />
    );
    for (const r of getAllByRole("radio")) expect(r.className).toContain("h-7");
  });
});
