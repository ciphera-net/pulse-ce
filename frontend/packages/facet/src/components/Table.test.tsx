import { describe, it, expect } from "vitest";
import { createRef } from "react";
import { render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { Table, THead, TBody, TR, TH, TD } from "./Table";

// A representative RuledTable used across several assertions.
function Fixture() {
  return (
    <Table aria-label="Invoices">
      <THead>
        <TR>
          <TH>Invoice</TH>
          <TH>Status</TH>
          <TH numeric>Amount</TH>
        </TR>
      </THead>
      <TBody>
        <TR>
          <TD>INV-0007</TD>
          <TD>Paid</TD>
          <TD numeric>49.00</TD>
        </TR>
        <TR>
          <TD>INV-0008</TD>
          <TD>Open</TD>
          <TD numeric>12.50</TD>
        </TR>
      </TBody>
    </Table>
  );
}

describe("Table", () => {
  it("renders a named, sharp, hairline-bordered table with the right structure", () => {
    render(<Fixture />);
    const table = screen.getByRole("table", { name: "Invoices" });
    expect(table.className).toContain("w-full");
    expect(table.className).toContain("text-sm");

    // Native semantics: 2 row groups (head + body), a header row + 2 body rows,
    // 3 column headers, 6 cells.
    expect(screen.getAllByRole("rowgroup")).toHaveLength(2);
    expect(screen.getAllByRole("row")).toHaveLength(3);
    expect(screen.getAllByRole("columnheader")).toHaveLength(3);
    expect(screen.getAllByRole("cell")).toHaveLength(6);

    // Wrapper is the sharp, bordered, horizontally scrollable container.
    const wrapper = table.closest("div") as HTMLElement;
    expect(wrapper.className).toContain("overflow-x-auto");
    expect(wrapper.className).toContain("border-border");
    expect(wrapper.className).toContain("rounded-none");
    expect(wrapper.className).not.toMatch(/rounded-(md|lg|xl|2xl|full)/);
  });

  it("styles header cells as the micro-label column cap under a muted head", () => {
    render(<Fixture />);
    const invoice = screen.getByRole("columnheader", { name: "Invoice" });
    // The size token survives cn/tailwind-merge (not collapsed by a color class).
    expect(invoice.className).toContain("text-micro-label");
    expect(invoice.className).toContain("uppercase");
    expect(invoice.className).not.toContain("font-mono");
    expect(invoice.className).toContain("font-semibold");
    expect(invoice.className).toContain("border-b");
    expect(invoice).toHaveAttribute("scope", "col");
    // Muted color is inherited from <thead>, not set on the cell.
    const thead = invoice.closest("thead") as HTMLElement;
    expect(thead.className).toContain("text-muted-foreground");
    expect(invoice.className).not.toContain("text-muted-foreground");
  });

  it("right-aligns numeric cells in mono tabular figures, plain cells otherwise", () => {
    render(<Fixture />);
    const amountHeader = screen.getByRole("columnheader", { name: "Amount" });
    expect(amountHeader.className).toContain("text-right");
    expect(amountHeader.className).toContain("tabular-nums");

    const amountCell = screen.getByRole("cell", { name: "49.00" });
    expect(amountCell.className).toContain("text-right");
    expect(amountCell.className).not.toContain("font-mono");
    expect(amountCell.className).toContain("tabular-nums");

    const plainCell = screen.getByRole("cell", { name: "INV-0007" });
    expect(plainCell.className).not.toContain("text-right");
    expect(plainCell.className).not.toContain("tabular-nums");
  });

  it("gives body rows the ruled divider + hover, and clears the last border", () => {
    render(<Fixture />);
    const rows = screen.getAllByRole("row");
    const [headerRow, firstBodyRow, lastBodyRow] = rows as HTMLElement[];
    // Header row is unadorned — the underline lives on the header cells.
    expect(headerRow!.className).not.toContain("hover:bg-muted");
    expect(firstBodyRow!.className).toContain("border-b");
    expect(firstBodyRow!.className).toContain("hover:bg-muted");
    expect(firstBodyRow!.className).toContain("transition-colors");
    expect(lastBodyRow!.className).toContain("last:border-0");
  });

  it("treats a bare <th> in the body as a row header (scope=row), overridable", () => {
    render(
      <Table>
        <TBody>
          <TR>
            <TH>Total</TH>
            <TD numeric>61.50</TD>
          </TR>
        </TBody>
      </Table>
    );
    const rowHeader = screen.getByRole("rowheader", { name: "Total" });
    expect(rowHeader).toHaveAttribute("scope", "row");
    expect(rowHeader.className).not.toContain("text-micro-label");
    expect(rowHeader.className).toContain("py-3");
  });

  it("keeps the overflow container keyboard-focusable so it can be scrolled", async () => {
    render(<Fixture />);
    const wrapper = screen.getByRole("table").closest("div") as HTMLElement;
    expect(wrapper).toHaveAttribute("tabindex", "0");
    expect(wrapper.className).toContain("focus-visible:ring-ring");

    // The wrapper is the only focusable node — Tab lands on it.
    await userEvent.tab();
    expect(wrapper).toHaveFocus();
  });

  it("forwards refs and merges className / passes through native attributes", () => {
    const tableRef = createRef<HTMLTableElement>();
    const cellRef = createRef<HTMLTableCellElement>();
    render(
      <Table ref={tableRef} className="my-table" containerClassName="max-h-96">
        <TBody>
          <TR>
            <TD ref={cellRef} className="font-bold" colSpan={2}>
              cell
            </TD>
          </TR>
        </TBody>
      </Table>
    );
    expect(tableRef.current?.tagName).toBe("TABLE");
    expect(tableRef.current?.className).toContain("my-table");
    expect(tableRef.current?.className).toContain("w-full");
    expect(tableRef.current?.closest("div")?.className).toContain("max-h-96");

    expect(cellRef.current?.tagName).toBe("TD");
    expect(cellRef.current?.className).toContain("font-bold");
    expect(cellRef.current?.className).toContain("px-4");
    expect(cellRef.current).toHaveAttribute("colspan", "2");
  });
});
