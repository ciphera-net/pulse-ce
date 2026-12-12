package api

import (
	"archive/zip"
	"bytes"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/xuri/excelize/v2"

	"github.com/ciphera/pulse-backend/internal/database"
)

// The three writers, each round-tripped: what goes in comes back with its type, null stays
// null, and every string cell Excel's CSV importer could execute is neutralised in CSV —
// and ONLY there (PULSE-108 / #784, absorbed into PULSE-132). A genuine .xlsx string cell is
// never a formula (excelize writes no <f>), so xlsx and JSON both carry the string untouched.

// writerFixture is a two-table export carrying every cell kind: formula-shaped strings, a
// negative NUMBER (which must never be neutralised), a nil (not measured) and a zero.
func writerFixture() *siteExport {
	daily := exportTableByName["daily"]
	pages := exportTableByName["pages"]
	return &siteExport{
		Domain: "example.com", Timezone: "Europe/Brussels",
		From: "2026-09-01", To: "2026-09-02",
		GeneratedAt: time.Date(2026, 9, 28, 23, 15, 0, 0, time.FixedZone("CEST", 2*3600)),
		Filters:     []database.DimensionFilter{{Dimension: "country", Operator: "is", Values: []string{"BE"}}},
		Grain:       "day",
		Limit:       100,
		Notes:       []string{"Pulse export for example.com.", "=HYPERLINK(\"http://evil\")"},
		Tables: []*exportTable{
			{
				Spec:    daily,
				Columns: []string{"date", "visitors", "visits", "pageviews", "bounce_rate", "visit_duration", "scroll_depth", "instrument"},
				Rows: [][]any{
					{"2026-09-01", 3, nil, 7, 33.3, 61.3, nil, "measured"},
					{"2026-09-02", 0, 0, 0, nil, nil, nil, "imported"},
				},
			},
			{
				Spec:      pages,
				Columns:   []string{"page", "visitors", "pageviews", "bounce_rate", "visit_duration"},
				Truncated: true,
				Rows: [][]any{
					{"=cmd|'/c calc'!A1", 5, 9, 40.0, -1.5},
					{"+1+1", 1, 1, nil, nil},
					{"-2", 1, 1, nil, nil},
					{"@SUM(A1)", 1, 1, nil, nil},
					{"\tTAB", 1, 1, nil, nil},
					{"\rCR", 1, 1, nil, nil},
					{"/pricing?a=1", 1, 1, nil, nil},
				},
			},
		},
	}
}

func TestNeutraliseFormula(t *testing.T) {
	for in, want := range map[string]string{
		"=1+1":         "'=1+1",
		"+1":           "'+1",
		"-1":           "'-1",
		"@A1":          "'@A1",
		"\tx":          "'\tx",
		"\rx":          "'\rx",
		"/page":        "/page",
		"a=b":          "a=b",
		"":             "",
		"'=already":    "'=already",
		"Île-de-Fra":   "Île-de-Fra",
		"2026-09-01":   "2026-09-01",
		" =leading sp": " =leading sp",
	} {
		if got := neutraliseFormula(in); got != want {
			t.Errorf("neutraliseFormula(%q) = %q, want %q", in, got, want)
		}
	}
}

func readZip(t *testing.T, body []byte) (names []string, files map[string][]byte) {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		t.Fatalf("not a zip: %v", err)
	}
	files = map[string][]byte{}
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, f.Name)
		files[f.Name] = b
	}
	return names, files
}

func TestExportCSVZipRoundTrip(t *testing.T) {
	body, contentType, ext, err := writeSiteExport(writerFixture(), "csv")
	if err != nil {
		t.Fatal(err)
	}
	if contentType != "application/zip" || ext != "zip" {
		t.Errorf("csv format = %s .%s, want application/zip .zip", contentType, ext)
	}
	names, files := readZip(t, body)
	if got := strings.Join(names, ","); got != "README.txt,daily.csv,pages.csv" {
		t.Errorf("zip entries = %s, want README.txt first, then one CSV per table in order", got)
	}
	// README.txt is the notes, verbatim: a text file, not a spreadsheet, so not neutralised.
	if got := string(files["README.txt"]); got != "Pulse export for example.com.\n=HYPERLINK(\"http://evil\")\n" {
		t.Errorf("README.txt = %q", got)
	}

	daily, err := csv.NewReader(bytes.NewReader(files["daily.csv"])).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(daily[0], ","); got != "date,visitors,visits,pageviews,bounce_rate,visit_duration,scroll_depth,instrument" {
		t.Errorf("daily header = %s", got)
	}
	// nil is an EMPTY cell and 0 is "0" — the two are never confused.
	if got := strings.Join(daily[1], ","); got != "2026-09-01,3,,7,33.3,61.3,,measured" {
		t.Errorf("daily row 1 = %s", got)
	}
	if got := strings.Join(daily[2], ","); got != "2026-09-02,0,0,0,,,,imported" {
		t.Errorf("daily row 2 = %s", got)
	}

	pages, err := csv.NewReader(bytes.NewReader(files["pages.csv"])).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"'=cmd|'/c calc'!A1", "'+1+1", "'-2", "'@SUM(A1)", "'\tTAB", "'\rCR", "/pricing?a=1"}
	for i, w := range want {
		if got := pages[i+1][0]; got != w {
			t.Errorf("pages row %d page = %q, want %q", i+1, got, w)
		}
	}
	// A negative NUMBER is data, never a formula: untouched.
	if got := pages[1][4]; got != "-1.5" {
		t.Errorf("negative number cell = %q, want -1.5 (numbers are never neutralised)", got)
	}
}

func TestExportXLSXRoundTrip(t *testing.T) {
	body, contentType, ext, err := writeSiteExport(writerFixture(), "xlsx")
	if err != nil {
		t.Fatal(err)
	}
	if ext != "xlsx" || !strings.Contains(contentType, "spreadsheetml") {
		t.Errorf("xlsx format = %s .%s", contentType, ext)
	}
	f, err := excelize.OpenReader(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("not a workbook: %v", err)
	}
	defer func() { _ = f.Close() }()

	if got := strings.Join(f.GetSheetList(), ","); got != "Notes,Daily,Pages" {
		t.Errorf("sheets = %s, want Notes first, then one per table", got)
	}
	if f.GetActiveSheetIndex() != 0 {
		t.Errorf("active sheet = %d, want Notes (0)", f.GetActiveSheetIndex())
	}
	cell := func(sheet, ref string) string {
		t.Helper()
		v, err := f.GetCellValue(sheet, ref)
		if err != nil {
			t.Fatalf("%s!%s: %v", sheet, ref, err)
		}
		return v
	}
	typ := func(sheet, ref string) excelize.CellType {
		t.Helper()
		ct, err := f.GetCellType(sheet, ref)
		if err != nil {
			t.Fatalf("%s!%s type: %v", sheet, ref, err)
		}
		return ct
	}
	// A numeric cell carries no string type (OOXML's default t is "n", which the stream
	// writer leaves implicit) and a value that parses as a number. A blank cell has no
	// value at all — so the two are told apart by the value, not by the type.
	numeric := func(sheet, ref string) bool {
		t.Helper()
		ct := typ(sheet, ref)
		if ct != excelize.CellTypeNumber && ct != excelize.CellTypeUnset {
			return false
		}
		_, err := strconv.ParseFloat(cell(sheet, ref), 64)
		return err == nil
	}

	// The notes are xlsx string cells, not CSV text: written untouched, no apostrophe.
	if got := cell("Notes", "A2"); got != "=HYPERLINK(\"http://evil\")" {
		t.Errorf("Notes!A2 = %q, want the note untouched", got)
	}

	// Numbers are NUMERIC cells, so a column sums and charts without conversion.
	for _, ref := range []string{"B2", "D2", "E2", "F2", "B3", "C3"} {
		if !numeric("Daily", ref) {
			t.Errorf("Daily!%s is not a numeric cell (type %v, value %q)", ref, typ("Daily", ref), cell("Daily", ref))
		}
	}
	rows, err := f.GetRows("Daily", excelize.Options{RawCellValue: true})
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(rows[1], "|"); got != "2026-09-01|3||7|33.3|61.3||measured" {
		t.Errorf("Daily row 2 = %s — nil must be a blank cell, never 0", got)
	}
	if got := strings.Join(rows[2][:4], "|"); got != "2026-09-02|0|0|0" {
		t.Errorf("Daily row 3 = %s — a real zero stays 0", got)
	}
	// A blank cell is ABSENT: no type and no value — not an empty string, not a zero.
	for _, ref := range []string{"C2", "G2", "E3"} {
		if ct, v := typ("Daily", ref), cell("Daily", ref); ct != excelize.CellTypeUnset || v != "" {
			t.Errorf("Daily!%s (nil) = type %v value %q, want a blank cell", ref, ct, v)
		}
	}
	if ct := typ("Daily", "H2"); ct == excelize.CellTypeNumber || ct == excelize.CellTypeUnset {
		t.Errorf("Daily!H2 (instrument) type = %v, want a string cell", ct)
	}

	// Formula-shaped strings are written untouched — no apostrophe — because excelize always
	// stores a Go string as a genuine string-typed cell, never a formula, so Excel has no
	// leading character to reinterpret; the negative number stays a number.
	for i, want := range []string{"=cmd|'/c calc'!A1", "+1+1", "-2", "@SUM(A1)", "\tTAB", "\rCR", "/pricing?a=1"} {
		ref := exportCellRef(1, i+2)
		if got := cell("Pages", ref); got != want {
			t.Errorf("Pages!%s = %q, want %q", ref, got, want)
		}
	}
	if got := cell("Pages", "E2"); got != "-1.5" {
		t.Errorf("Pages!E2 = %q, want -1.5", got)
	}
	if !numeric("Pages", "E2") {
		t.Errorf("Pages!E2 is not a numeric cell (type %v)", typ("Pages", "E2"))
	}
	// …and a formula-shaped string is still a STRING cell, not a number or a formula — its
	// recorded xlsx cell type, not its content, is what Excel goes by.
	if numeric("Pages", "A4") {
		t.Error("Pages!A4 (-2) reads as a number")
	}
	if formula, _ := f.GetCellFormula("Pages", "A2"); formula != "" {
		t.Errorf("Pages!A2 carries a formula %q", formula)
	}

	// A bold header row, frozen.
	styleID, err := f.GetCellStyle("Pages", "A1")
	if err != nil {
		t.Fatal(err)
	}
	style, err := f.GetStyle(styleID)
	if err != nil {
		t.Fatal(err)
	}
	if style.Font == nil || !style.Font.Bold {
		t.Error("Pages header is not bold")
	}
	panes, err := f.GetPanes("Pages")
	if err != nil {
		t.Fatal(err)
	}
	if !panes.Freeze || panes.YSplit != 1 || panes.TopLeftCell != "A2" {
		t.Errorf("Pages panes = %+v, want the header row frozen", panes)
	}
}

func TestExportJSONRoundTrip(t *testing.T) {
	body, contentType, ext, err := writeSiteExport(writerFixture(), "json")
	if err != nil {
		t.Fatal(err)
	}
	if ext != "json" || !strings.HasPrefix(contentType, "application/json") {
		t.Errorf("json format = %s .%s", contentType, ext)
	}
	var doc struct {
		Site        string `json:"site"`
		Range       struct{ From, To string }
		Timezone    string `json:"timezone"`
		GeneratedAt string `json:"generated_at"`
		Filters     []struct {
			Dimension string   `json:"dimension"`
			Operator  string   `json:"operator"`
			Values    []string `json:"values"`
		} `json:"filters"`
		Grain  *string  `json:"grain"`
		Notes  []string `json:"notes"`
		Tables map[string]struct {
			Columns   []string `json:"columns"`
			Rows      [][]any  `json:"rows"`
			Truncated bool     `json:"truncated"`
		} `json:"tables"`
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, body)
	}
	if doc.Site != "example.com" || doc.Range.From != "2026-09-01" || doc.Range.To != "2026-09-02" || doc.Timezone != "Europe/Brussels" {
		t.Errorf("header = %+v", doc)
	}
	if doc.GeneratedAt != "2026-09-28T23:15:00+02:00" {
		t.Errorf("generated_at = %q, want the site-local instant with its offset", doc.GeneratedAt)
	}
	if doc.Grain == nil || *doc.Grain != "day" || len(doc.Filters) != 1 || doc.Filters[0].Values[0] != "BE" || len(doc.Notes) != 2 {
		t.Errorf("grain/filters/notes = %v %+v %v", doc.Grain, doc.Filters, doc.Notes)
	}

	daily := doc.Tables["daily"]
	if daily.Rows[0][2] != nil || daily.Rows[0][6] != nil {
		t.Errorf("daily row 0 = %v — nil must be JSON null, never 0", daily.Rows[0])
	}
	if n, ok := daily.Rows[1][2].(json.Number); !ok || n.String() != "0" {
		t.Errorf("daily row 1 visits = %#v, want the number 0", daily.Rows[1][2])
	}
	if n, ok := daily.Rows[0][4].(json.Number); !ok || n.String() != "33.3" {
		t.Errorf("daily row 0 bounce = %#v, want the number 33.3", daily.Rows[0][4])
	}

	// JSON is data for a program: strings exactly as stored, no apostrophe, no HTML escaping.
	pages := doc.Tables["pages"]
	if !pages.Truncated {
		t.Error("pages.truncated = false, want true")
	}
	if got := pages.Rows[0][0]; got != "=cmd|'/c calc'!A1" {
		t.Errorf("JSON page = %q, want it untouched", got)
	}
	if doc.Notes[1] != "=HYPERLINK(\"http://evil\")" {
		t.Errorf("JSON note = %q, want it untouched", doc.Notes[1])
	}
	if bytes.Contains(body, []byte(`<`)) || bytes.Contains(body, []byte(`&`)) {
		t.Error("the JSON escaped HTML characters")
	}

	// An export with no daily table has a null grain, and no filters is [], never null.
	e := writerFixture()
	e.Grain, e.Filters = "", nil
	body, _, _, err = writeSiteExport(e, "json")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(body, []byte(`"grain":null`)) || !bytes.Contains(body, []byte(`"filters":[]`)) {
		t.Errorf("no-grain, no-filter JSON = %s", body)
	}
}

func TestExportWritersRefuseAnUnknownCellType(t *testing.T) {
	for _, format := range exportFormats {
		e := writerFixture()
		e.Tables[1].Rows[0][1] = int64(5) // a type no leaf produces: refused, never guessed at
		if _, _, _, err := writeSiteExport(e, format); err == nil {
			t.Errorf("%s: an int64 cell was written, want an error", format)
		}
	}
}

func TestExportJSONEmptyTableIsAnEmptyArray(t *testing.T) {
	e := writerFixture()
	e.Tables[1].Rows = nil
	body, _, _, err := writeSiteExport(e, "json")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(body, []byte(`"rows":[]`)) {
		t.Errorf("an empty table's rows are not []: %s", body)
	}
}

// The events a team named were called goals until 17-11-2026, and until then the downloads said
// so: a sheet "Goals", a file goals.csv, a JSON key "goals", a column goal_name. Every format
// now says named events and name, and none says goal anywhere a reader or a program meets it.
func TestExportNamedEventsSayGoalInNoFormat(t *testing.T) {
	spec := exportTableByName["named_events"]
	if spec == nil {
		t.Fatal("the registry has no named_events table")
	}
	e := &siteExport{
		Domain: "example.com", Timezone: "Europe/Brussels",
		From: "2026-09-01", To: "2026-09-02",
		GeneratedAt: time.Date(2026, 9, 28, 23, 15, 0, 0, time.UTC),
		Limit:       100,
		Notes:       []string{"Pulse export for example.com."},
		Tables: []*exportTable{{
			Spec:    spec,
			Columns: []string{"event_name", "name", "count", "visitors"},
			Rows:    [][]any{{"signup_click", "Sign up", 12, 10}},
		}},
	}
	saysGoal := func(s string) bool { return strings.Contains(strings.ToLower(s), "goal") }

	// The workbook.
	body, _, _, err := writeSiteExport(e, "xlsx")
	if err != nil {
		t.Fatal(err)
	}
	f, err := excelize.OpenReader(bytes.NewReader(body))
	if err != nil {
		t.Fatalf("not a workbook: %v", err)
	}
	defer func() { _ = f.Close() }()
	if got := strings.Join(f.GetSheetList(), ","); got != "Notes,Named events" {
		t.Errorf("sheets = %s, want Notes,Named events", got)
	}
	var heads []string
	for _, ref := range []string{"A1", "B1", "C1", "D1"} {
		v, err := f.GetCellValue("Named events", ref)
		if err != nil {
			t.Fatalf("Named events!%s: %v", ref, err)
		}
		heads = append(heads, v)
	}
	if got := strings.Join(heads, ","); got != "event_name,name,count,visitors" {
		t.Errorf("workbook headings = %s, want event_name,name,count,visitors", got)
	}
	if v, _ := f.GetCellValue("Named events", "B2"); v != "Sign up" {
		t.Errorf("Named events!B2 = %q, want the name the team gave", v)
	}
	for _, sheet := range f.GetSheetList() {
		rows, err := f.GetRows(sheet)
		if err != nil {
			t.Fatalf("%s: %v", sheet, err)
		}
		for _, row := range rows {
			for _, v := range row {
				if saysGoal(v) {
					t.Errorf("the workbook says goal on sheet %q: %q", sheet, v)
				}
			}
		}
		if saysGoal(sheet) {
			t.Errorf("a sheet is still named %q", sheet)
		}
	}

	// The CSV zip: its file names, and every cell of the table's file.
	body, _, _, err = writeSiteExport(e, "csv")
	if err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(body), int64(len(body)))
	if err != nil {
		t.Fatal(err)
	}
	var files []string
	var records [][]string
	for _, zf := range zr.File {
		files = append(files, zf.Name)
		if saysGoal(zf.Name) {
			t.Errorf("the zip holds a file named %q", zf.Name)
		}
		rc, err := zf.Open()
		if err != nil {
			t.Fatal(err)
		}
		raw, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatal(err)
		}
		if saysGoal(string(raw)) {
			t.Errorf("%s says goal: %q", zf.Name, raw)
		}
		if zf.Name == "named_events.csv" {
			if records, err = csv.NewReader(bytes.NewReader(raw)).ReadAll(); err != nil {
				t.Fatal(err)
			}
		}
	}
	if got := strings.Join(files, ","); got != "README.txt,named_events.csv" {
		t.Errorf("zip files = %s, want README.txt,named_events.csv", got)
	}
	if len(records) != 2 {
		t.Fatalf("named_events.csv has %d records, want a header and one row", len(records))
	}
	if got := strings.Join(records[0], ","); got != "event_name,name,count,visitors" {
		t.Errorf("named_events.csv header = %q, want event_name,name,count,visitors", got)
	}
	if got := strings.Join(records[1], ","); got != "signup_click,Sign up,12,10" {
		t.Errorf("named_events.csv row = %q", got)
	}

	// The JSON: the table's key, its columns, and the whole document.
	body, _, _, err = writeSiteExport(e, "json")
	if err != nil {
		t.Fatal(err)
	}
	if saysGoal(string(body)) {
		t.Errorf("the JSON says goal: %s", body)
	}
	var doc struct {
		Tables map[string]struct {
			Columns []string `json:"columns"`
			Rows    [][]any  `json:"rows"`
		} `json:"tables"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Tables) != 1 {
		t.Errorf("json tables = %d keys, want the one named_events", len(doc.Tables))
	}
	table, ok := doc.Tables["named_events"]
	if !ok {
		t.Fatalf("json has no tables.named_events: %s", body)
	}
	if got := strings.Join(table.Columns, ","); got != "event_name,name,count,visitors" {
		t.Errorf("json tables.named_events.columns = %q, want event_name,name,count,visitors", got)
	}
	if len(table.Rows) != 1 || fmt.Sprint(table.Rows[0]) != "[signup_click Sign up 12 10]" {
		t.Errorf("json tables.named_events.rows = %v", table.Rows)
	}
}

// No table, column or title of the registry says goal, and every title fits a sheet name. An
// alias is the one place the old name lives, and only a request reads it.
func TestExportRegistrySaysGoalNowhere(t *testing.T) {
	for _, spec := range exportTableRegistry {
		if strings.Contains(strings.ToLower(spec.Name), "goal") || strings.Contains(strings.ToLower(spec.Title), "goal") {
			t.Errorf("table %q (%q) says goal", spec.Name, spec.Title)
		}
		for _, c := range spec.Columns {
			if strings.Contains(strings.ToLower(c.Name), "goal") {
				t.Errorf("%s: column %q says goal", spec.Name, c.Name)
			}
		}
		if len(spec.Title) > 31 {
			t.Errorf("%s: title %q is longer than Excel's 31 characters", spec.Name, spec.Title)
		}
	}
}
