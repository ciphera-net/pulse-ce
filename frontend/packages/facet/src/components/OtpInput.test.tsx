import { describe, it, expect, vi } from "vitest";
import { render } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { OtpInput } from "./OtpInput";

describe("OtpInput", () => {
  it("renders `length` sharp digit boxes", () => {
    const { getAllByRole } = render(
      <OtpInput value={["", "", "", "", "", ""]} onChange={() => {}} onComplete={() => {}} />
    );
    const boxes = getAllByRole("textbox");
    expect(boxes.length).toBe(6);
    expect(boxes[0]!.className).toContain("rounded-none");
  });

  it("advances and reports change on digit entry", async () => {
    const onChange = vi.fn();
    const { getAllByRole } = render(
      <OtpInput value={["", "", "", "", "", ""]} onChange={onChange} onComplete={() => {}} />
    );
    await userEvent.type(getAllByRole("textbox")[0]!, "5");
    expect(onChange).toHaveBeenCalledWith(["5", "", "", "", "", ""]);
  });
});
