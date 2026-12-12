package api

import (
	"archive/zip"
	"bytes"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/xuri/excelize/v2"

	"github.com/ciphera/pulse-backend/internal/database"
)

// ─── The export's three writers (PULSE-132, design §9.2) ─────────────────────
//
// csv  — a zip: README.txt (the notes) and one CSV per table.
// xlsx — a workbook: the Notes sheet FIRST, then one sheet per table, a bold frozen header,
//        numbers as numeric cells and a blank cell for a value nobody measured.
// json — one object: the export's facts, the notes, and every table as columns + rows.
//
// A cell is one of four things, and a writer refuses anything else rather than guessing at
// it: nil (not measured), a string, an int, a float64. Null stays null in every format — an
// empty CSV cell, a blank Excel cell, JSON null — and is never written as a zero.

// neutraliseFormula defuses a string cell a CSV reader would read as a formula (PULSE-108,
// pulse-backend#784): a leading = + - or @ — and tab or carriage return, which some
// spreadsheets strip before looking again — gets a leading apostrophe, so Excel's CSV
// importer treats the cell as text rather than evaluating it. Page paths, referrers, UTM
// values, event names and property values are all visitor- or customer-supplied, which is
// what makes this necessary. Numbers are not strings and are never touched.
//
// This is a CSV-only defence (see exportXLSXCell for why xlsx needs none, and
// writeExportJSON: JSON is data for a program, not a sheet, and is not touched).
func neutraliseFormula(s string) string {
	if s == "" {
		return s
	}
	switch s[0] {
	case '=', '+', '-', '@', '\t', '\r':
		return "'" + s
	}
	return s
}

// checkExportCell refuses a cell outside the four kinds a writer knows.
func checkExportCell(v any) error {
	switch v.(type) {
	case nil, string, int, float64:
		return nil
	}
	return fmt.Errorf("export cell of unsupported type %T", v)
}

// exportCSVCell renders a cell for a CSV file.
func exportCSVCell(v any) (string, error) {
	switch x := v.(type) {
	case nil:
		return "", nil
	case string:
		return neutraliseFormula(x), nil
	case int:
		return strconv.Itoa(x), nil
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64), nil
	}
	return "", checkExportCell(v)
}

// exportXLSXCell renders a cell for a worksheet: numbers stay numbers, so a column sums and
// charts without a "convert to number" step; nil stays nil, which the stream writer leaves
// blank; strings are written exactly as stored, with no leading-apostrophe defence.
//
// The CSV defence does not carry over: excelize (github.com/xuri/excelize/v2) always writes
// a Go string as a genuine string-typed cell (shared string or inline string — never a
// formula: no <f> element is ever emitted for one), so Excel cannot evaluate it regardless
// of its first character. Prepending "'" here would not be neutralising anything real — it
// sets no quotePrefix style, so nothing tells Excel to hide the character on render, and the
// apostrophe becomes a visible, wrong first character of the customer's own data (a "-10%"
// event property rendering as "'-10%"). Verified by inspecting the raw sheet XML excelize
// produces: the cell carries t="inlineStr", not t="str" with an <f>.
func exportXLSXCell(v any) (any, error) {
	if err := checkExportCell(v); err != nil {
		return nil, err
	}
	return v, nil
}

// writeSiteExport renders the export in the requested format: the body, its media type and
// the filename extension.
func writeSiteExport(e *siteExport, format string) ([]byte, string, string, error) {
	switch format {
	case "csv":
		body, err := writeExportCSVZip(e)
		return body, "application/zip", "zip", err
	case "xlsx":
		body, err := writeExportXLSX(e)
		return body, "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet", "xlsx", err
	case "json":
		body, err := writeExportJSON(e)
		return body, "application/json; charset=utf-8", "json", err
	}
	return nil, "", "", fmt.Errorf("unsupported export format %q", format)
}

// exportCSV renders one table as CSV: a header row, then its rows. UTF-8, comma-separated,
// no byte-order mark (the workbook is the format for Excel; CSV is for programs, several of
// which read a BOM into the first header).
func exportCSV(t *exportTable) ([]byte, error) {
	var buf bytes.Buffer
	w := csv.NewWriter(&buf)
	header := make([]string, len(t.Columns))
	for i, c := range t.Columns {
		header[i] = neutraliseFormula(c)
	}
	if err := w.Write(header); err != nil {
		return nil, err
	}
	record := make([]string, len(t.Columns))
	for _, row := range t.Rows {
		for i, v := range row {
			cell, err := exportCSVCell(v)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", t.Spec.Name, err)
			}
			record[i] = cell
		}
		if err := w.Write(record); err != nil {
			return nil, err
		}
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// writeExportCSVZip is the csv format: README.txt first, then <table>.csv in registry order.
func writeExportCSVZip(e *siteExport) ([]byte, error) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	add := func(name string, body []byte) error {
		w, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zip.Deflate, Modified: e.GeneratedAt})
		if err != nil {
			return err
		}
		_, err = w.Write(body)
		return err
	}
	if err := add("README.txt", []byte(strings.Join(e.Notes, "\n")+"\n")); err != nil {
		return nil, fmt.Errorf("write README.txt: %w", err)
	}
	for _, t := range e.Tables {
		body, err := exportCSV(t)
		if err != nil {
			return nil, fmt.Errorf("write %s.csv: %w", t.Spec.Name, err)
		}
		if err := add(t.Spec.Name+".csv", body); err != nil {
			return nil, fmt.Errorf("write %s.csv: %w", t.Spec.Name, err)
		}
	}
	if err := zw.Close(); err != nil {
		return nil, fmt.Errorf("close zip: %w", err)
	}
	return buf.Bytes(), nil
}

// exportNotesSheet is the workbook's first sheet (W4: "Notes").
const exportNotesSheet = "Notes"

// writeExportXLSX is the xlsx format. Every sheet is written through a StreamWriter, which
// holds one row at a time rather than a DOM of the whole sheet — the difference between a
// 50,000-row table costing its XML and costing its XML several times over.
func writeExportXLSX(e *siteExport) ([]byte, error) {
	f := excelize.NewFile()
	defer func() { _ = f.Close() }()

	bold, err := f.NewStyle(&excelize.Style{Font: &excelize.Font{Bold: true}})
	if err != nil {
		return nil, fmt.Errorf("xlsx style: %w", err)
	}

	// * NewFile's only sheet becomes Notes, so it is the first tab and the active one.
	if err := f.SetSheetName(f.GetSheetName(0), exportNotesSheet); err != nil {
		return nil, fmt.Errorf("xlsx notes sheet: %w", err)
	}
	sw, err := f.NewStreamWriter(exportNotesSheet)
	if err != nil {
		return nil, fmt.Errorf("xlsx notes sheet: %w", err)
	}
	if err := sw.SetColWidth(1, 1, 120); err != nil {
		return nil, fmt.Errorf("xlsx notes sheet: %w", err)
	}
	for i, n := range e.Notes {
		var cell any = n
		if i == 0 {
			cell = excelize.Cell{StyleID: bold, Value: cell}
		}
		if err := sw.SetRow(exportCellRef(1, i+1), []any{cell}); err != nil {
			return nil, fmt.Errorf("xlsx notes sheet: %w", err)
		}
	}
	if err := sw.Flush(); err != nil {
		return nil, fmt.Errorf("xlsx notes sheet: %w", err)
	}

	for _, t := range e.Tables {
		if err := writeExportSheet(f, t, bold); err != nil {
			return nil, fmt.Errorf("xlsx %s sheet: %w", t.Spec.Name, err)
		}
	}
	f.SetActiveSheet(0)

	buf, err := f.WriteToBuffer()
	if err != nil {
		return nil, fmt.Errorf("xlsx write: %w", err)
	}
	return buf.Bytes(), nil
}

// writeExportSheet writes one table as a sheet named by its title.
func writeExportSheet(f *excelize.File, t *exportTable, bold int) error {
	if _, err := f.NewSheet(t.Spec.Title); err != nil {
		return err
	}
	sw, err := f.NewStreamWriter(t.Spec.Title)
	if err != nil {
		return err
	}
	// * Both must precede the first SetRow (a StreamWriter writes the sheet's XML in order).
	if err := sw.SetColWidth(1, len(t.Columns), 18); err != nil {
		return err
	}
	if err := sw.SetPanes(&excelize.Panes{Freeze: true, YSplit: 1, TopLeftCell: "A2", ActivePane: "bottomLeft"}); err != nil {
		return err
	}
	header := make([]any, len(t.Columns))
	for i, c := range t.Columns {
		header[i] = excelize.Cell{StyleID: bold, Value: c}
	}
	if err := sw.SetRow("A1", header); err != nil {
		return err
	}
	cells := make([]any, len(t.Columns))
	for r, row := range t.Rows {
		for i, v := range row {
			cell, err := exportXLSXCell(v)
			if err != nil {
				return err
			}
			cells[i] = cell
		}
		if err := sw.SetRow(exportCellRef(1, r+2), cells); err != nil {
			return err
		}
	}
	return sw.Flush()
}

// exportCellRef is a cell's A1 name. The coordinates are always valid (1-based, far inside
// Excel's grid), so the conversion cannot fail for any row this export writes.
func exportCellRef(col, row int) string {
	ref, _ := excelize.CoordinatesToCellName(col, row)
	return ref
}

// exportJSONDocument is the json format's one object.
type exportJSONDocument struct {
	Site        string                     `json:"site"`
	Range       exportJSONRange            `json:"range"`
	Timezone    string                     `json:"timezone"`
	GeneratedAt string                     `json:"generated_at"`
	Filters     []exportJSONFilter         `json:"filters"`
	Grain       *string                    `json:"grain"`
	Notes       []string                   `json:"notes"`
	Tables      map[string]exportJSONTable `json:"tables"`
}

type exportJSONRange struct {
	From string `json:"from"`
	To   string `json:"to"`
}

type exportJSONFilter struct {
	Dimension string   `json:"dimension"`
	Operator  string   `json:"operator"`
	Values    []string `json:"values"`
}

type exportJSONTable struct {
	Columns []string `json:"columns"`
	Rows    [][]any  `json:"rows"`
	// Truncated says the table has more rows than it ships (the row limit or the cap); the
	// notes say which.
	Truncated bool `json:"truncated"`
}

// writeExportJSON is the json format. Strings are exactly as stored (no neutralisation, no
// HTML escaping): a program reading this wants the value, not a spreadsheet's defence.
func writeExportJSON(e *siteExport) ([]byte, error) {
	doc := exportJSONDocument{
		Site:        e.Domain,
		Range:       exportJSONRange{From: e.From, To: e.To},
		Timezone:    e.Timezone,
		GeneratedAt: e.GeneratedAt.Format(time.RFC3339),
		Filters:     exportJSONFilters(e.Filters),
		Notes:       e.Notes,
		Tables:      make(map[string]exportJSONTable, len(e.Tables)),
	}
	if e.Grain != "" {
		g := e.Grain
		doc.Grain = &g
	}
	for _, t := range e.Tables {
		rows := make([][]any, len(t.Rows))
		for i, row := range t.Rows {
			for _, v := range row {
				if err := checkExportCell(v); err != nil {
					return nil, fmt.Errorf("%s: %w", t.Spec.Name, err)
				}
			}
			rows[i] = row
		}
		doc.Tables[t.Spec.Name] = exportJSONTable{Columns: t.Columns, Rows: rows, Truncated: t.Truncated}
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(doc); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// exportJSONFilters is the filters as applied, [] when there are none (never null).
func exportJSONFilters(filters []database.DimensionFilter) []exportJSONFilter {
	out := make([]exportJSONFilter, 0, len(filters))
	for _, f := range filters {
		out = append(out, exportJSONFilter{Dimension: f.Dimension, Operator: f.Operator, Values: f.Values})
	}
	return out
}
