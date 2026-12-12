"use client";

import * as React from "react";

import { cn } from "../utils/cn";

/**
 * Which table section a cell/row lives in. Drives the head-vs-body styling
 * variant for `TR`/`TH` without any consumer wiring — `THead`/`TBody` provide
 * it, everything else reads it. Defaults to `"body"` so bare rows/cells dropped
 * straight under `Table` still render as body content.
 */
type TableSection = "head" | "body";
const TableSectionContext = React.createContext<TableSection>("body");

export interface TableProps extends React.HTMLAttributes<HTMLTableElement> {
  /** Class names for the outer scroll container (the bordered, `overflow-x-auto` box). */
  containerClassName?: string;
}

/**
 * Presentational ruled table — the Facet "RuledTable" primitive. Hairline
 * border, 0-radius, no zebra, no lift; hover brightens the row surface. Pure
 * styling contract with **no** sort/filter/selection logic — compose it with
 * `THead`/`TBody`/`TR`/`TH`/`TD` exactly like a native `<table>`.
 *
 * The `<table>` is wrapped in an `overflow-x-auto` container that is itself
 * keyboard-focusable (`tabIndex={0}`), so keyboard-only users can scroll a
 * table that is wider than its column — the `scrollable-region-focusable`
 * accessibility requirement for horizontally overflowing content. Name the
 * table for assistive tech by passing `aria-label` / `aria-labelledby` (they
 * land on the `<table>`), or render a native `<caption>` as the first child.
 *
 * @example
 * <Table aria-label="Invoices">
 *   <THead>
 *     <TR>
 *       <TH>Invoice</TH>
 *       <TH>Status</TH>
 *       <TH numeric>Amount</TH>
 *     </TR>
 *   </THead>
 *   <TBody>
 *     <TR>
 *       <TD>INV-0007</TD>
 *       <TD><StatusChip tone="success">Paid</StatusChip></TD>
 *       <TD numeric>€49.00</TD>
 *     </TR>
 *   </TBody>
 * </Table>
 */
const Table = React.forwardRef<HTMLTableElement, TableProps>(
  ({ className, containerClassName, ...props }, ref) => (
    <div
      // Focusable so keyboard users can scroll the horizontal overflow; the
      // ring matches the house focus convention (button.tsx).
      tabIndex={0}
      className={cn(
        "relative w-full overflow-x-auto rounded-none border border-border focus-visible:outline-none focus-visible:ring-1 focus-visible:ring-ring",
        containerClassName
      )}
    >
      <table ref={ref} className={cn("w-full text-sm", className)} {...props} />
    </div>
  )
);
Table.displayName = "Table";

/**
 * Table header section. Renders `<thead>` and marks its rows/cells as the head
 * variant. The muted header color is set here (an inherited property) so it
 * never collides with the `text-micro-label` size token on the cells — see the
 * note in `TH`.
 */
const THead = React.forwardRef<
  HTMLTableSectionElement,
  React.HTMLAttributes<HTMLTableSectionElement>
>(({ className, ...props }, ref) => (
  <TableSectionContext.Provider value="head">
    <thead ref={ref} className={cn("text-muted-foreground", className)} {...props} />
  </TableSectionContext.Provider>
));
THead.displayName = "THead";

/** Table body section. Renders `<tbody>` and marks its rows/cells as body content. */
const TBody = React.forwardRef<
  HTMLTableSectionElement,
  React.HTMLAttributes<HTMLTableSectionElement>
>(({ className, ...props }, ref) => (
  <TableSectionContext.Provider value="body">
    <tbody ref={ref} className={cn(className)} {...props} />
  </TableSectionContext.Provider>
));
TBody.displayName = "TBody";

/**
 * Table row. Body rows carry the hairline divider + hover brighten
 * (`hover:bg-muted`); the last body row drops its border since the container
 * supplies the bottom edge. Header rows are unadorned — the underline lives on
 * the header cells.
 */
const TR = React.forwardRef<HTMLTableRowElement, React.HTMLAttributes<HTMLTableRowElement>>(
  ({ className, ...props }, ref) => {
    const section = React.useContext(TableSectionContext);
    return (
      <tr
        ref={ref}
        className={cn(
          section === "body" &&
            "border-b border-border transition-colors last:border-0 hover:bg-muted",
          className
        )}
        {...props}
      />
    );
  }
);
TR.displayName = "TR";

interface CellNumericProps {
  /** Right-align and render in mono tabular figures — for currency, counts, timestamps. */
  numeric?: boolean;
}

export interface THProps
  extends React.ThHTMLAttributes<HTMLTableCellElement>,
    CellNumericProps {}

/**
 * Header cell (`<th>`). Inside `THead` it renders the micro-label column cap
 * (11px mono uppercase, 0.08em tracking, hairline underline); used as a body
 * row-header it renders a plain medium-weight cell. `scope` defaults to `col`
 * in the head and `row` in the body, and can be overridden.
 *
 * Note: the muted color is inherited from `THead` rather than set here, because
 * `cn`/tailwind-merge treats the custom `text-micro-label` font-size token and
 * `text-muted-foreground` as the same `text-*` group and would drop one of them.
 */
const TH = React.forwardRef<HTMLTableCellElement, THProps>(
  ({ className, numeric, scope, ...props }, ref) => {
    const section = React.useContext(TableSectionContext);
    const isHead = section === "head";
    return (
      <th
        ref={ref}
        scope={scope ?? (isHead ? "col" : "row")}
        className={cn(
          isHead
            ? "border-b border-border px-4 py-2.5 text-left align-middle font-semibold uppercase tracking-[0.08em] text-micro-label"
            : "px-4 py-3 text-left align-middle font-medium",
          numeric && "text-right tabular-nums",
          className
        )}
        {...props}
      />
    );
  }
);
TH.displayName = "TH";

export interface TDProps
  extends React.TdHTMLAttributes<HTMLTableCellElement>,
    CellNumericProps {}

/**
 * Data cell (`<td>`). `numeric` right-aligns it and switches to mono tabular
 * figures so columns of numbers line up.
 */
const TD = React.forwardRef<HTMLTableCellElement, TDProps>(
  ({ className, numeric, ...props }, ref) => (
    <td
      ref={ref}
      className={cn(
        "px-4 py-3 align-middle",
        numeric && "text-right tabular-nums",
        className
      )}
      {...props}
    />
  )
);
TD.displayName = "TD";

export { Table, THead, TBody, TR, TH, TD };
