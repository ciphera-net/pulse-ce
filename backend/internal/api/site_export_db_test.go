package api

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/xuri/excelize/v2"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// DB-backed tests of GET /sites/:id/export (PULSE-132) over seeded events: every format from
// real reads, the conviction filter end to end, the dashboard filters, null visits, the
// audit row, the member-only gate, and the daily table past a year.
//
// MUTATION CHECKS: swap verifySiteOwnership for verifySiteAccess and the foreign-tenant case
// goes red (and TestOnlyShareHandlersUseVerifySiteAccess); drop the audit write and the
// site_exported count goes red; route the pageview tables through the unstripped filters and
// the event_name case goes red; remove neutraliseFormula from the CSV writer and the
// utm_source cell goes red.

type siteExportJSON struct {
	Site     string `json:"site"`
	Range    struct{ From, To string }
	Timezone string   `json:"timezone"`
	Grain    *string  `json:"grain"`
	Notes    []string `json:"notes"`
	Tables   map[string]struct {
		Columns   []string `json:"columns"`
		Rows      [][]any  `json:"rows"`
		Truncated bool     `json:"truncated"`
	} `json:"tables"`
}

func exportGet(t *testing.T, r *gin.Engine, siteID string, q url.Values) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/sites/"+siteID+"/export?"+q.Encode(), nil))
	return w
}

func decodeExportJSON(t *testing.T, w *httptest.ResponseRecorder) siteExportJSON {
	t.Helper()
	var doc siteExportJSON
	dec := json.NewDecoder(bytes.NewReader(w.Body.Bytes()))
	dec.UseNumber()
	if err := dec.Decode(&doc); err != nil {
		t.Fatalf("decode export JSON: %v\n%s", err, w.Body.String())
	}
	return doc
}

// rowStrings renders a JSON table's rows for comparison, with null spelled <nil>.
func rowStrings(rows [][]any) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		cells := make([]string, len(r))
		for j, c := range r {
			if c == nil {
				cells[j] = "<nil>"
				continue
			}
			cells[j] = fmt.Sprint(c)
		}
		out[i] = strings.Join(cells, "|")
	}
	return out
}

func TestSiteExportHandlerOverSeededEvents(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ensurePartitionsBack(t, db, 1)
	gin.SetMode(gin.TestMode)
	ctx := context.Background()

	org := dbtesting.SeedOrg(t, db)
	otherOrg := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)
	if _, err := db.DB().Exec(`UPDATE sites SET timezone = 'Europe/Brussels' WHERE id = $1`, site.ID); err != nil {
		t.Fatal(err)
	}
	loaded, err := db.GetSiteByID(ctx, site.ID)
	if err != nil || loaded == nil {
		t.Fatalf("load site: %v", err)
	}
	brussels := mustLoc(t, "Europe/Brussels")
	now := time.Now().In(brussels)
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, brussels)
	day1, day2, day3 := today.AddDate(0, 0, -3), today.AddDate(0, 0, -2), today.AddDate(0, 0, -1)
	d := func(t time.Time) string { return t.Format("2006-01-02") }
	t.Cleanup(func() {
		_, _ = db.DB().Exec(`DELETE FROM events WHERE site_id = $1`, site.ID)
		_, _ = db.DB().Exec(`DELETE FROM goals WHERE site_id = $1`, site.ID)
		_, _ = db.DB().Exec(`DELETE FROM org_audit_log WHERE org_id = $1`, org)
	})

	insert := func(session, event, path, browser string, utmSource any, props string, at time.Time) {
		t.Helper()
		if _, err := db.DB().Exec(`
			INSERT INTO events (id, site_id, session_id, event_name, path, device_type, browser, utm_source, properties, timestamp)
			VALUES ($1, $2, $3, $4, $5, 'desktop', $6, $7, $8::jsonb, $9)`,
			uuid.New().String(), site.ID, session, event, path, browser, utmSource, props, at); err != nil {
			t.Fatalf("insert event: %v", err)
		}
	}
	s1, s2, bot := "s1-"+uuid.New().String()[:28], "s2-"+uuid.New().String()[:28], "bt-"+uuid.New().String()[:28]
	noon1, noon2 := day1.Add(12*time.Hour), day2.Add(12*time.Hour)
	insert(s1, "pageview", "/", "Chrome", nil, `{}`, noon1)
	insert(s1, "pageview", "/pricing", "Chrome", nil, `{}`, noon1.Add(5*time.Minute))
	insert(s1, "signup", "/pricing", "Chrome", nil, `{"plan":"pro"}`, noon1.Add(6*time.Minute))
	insert(s2, "pageview", "/", "Firefox", "=HYPERLINK(1)", `{}`, noon2)
	insert(s2, "signup", "/", "Firefox", nil, `{"plan":"free"}`, noon2.Add(time.Minute))
	insert(s2, "download", "/", "Firefox", nil, `{}`, noon2.Add(2*time.Minute))
	// A convicted session: its page must be in no table.
	insert(bot, "pageview", "/secret-bot", "Chrome", nil, `{}`, noon2)
	verdict := dbtesting.PreviousVerdict(t, db, site.ID)
	if _, err := db.DB().Exec(`UPDATE events SET cerberus_verdict_id = $3 WHERE site_id = $1 AND session_id = $2`, site.ID, bot, verdict); err != nil {
		t.Fatal(err)
	}
	// No closed day is confirmed in dashboard_daily, so the Daily table computes every day live
	// from these events (D2, PULSE-236: it read frozen daily_stats rows before). day3 has none.
	if _, err := db.CreateGoal(ctx, site.ID, "Sign-ups", "signup"); err != nil {
		t.Fatalf("create goal: %v", err)
	}

	member := gin.New()
	member.Use(setOrg(org))
	member.GET("/sites/:id/export", ExportSiteHandler(db))

	base := func(tables, format string) url.Values {
		return url.Values{"tables": {tables}, "from": {d(day1)}, "to": {d(day3)}, "format": {format}}
	}

	// ── JSON: every table from the real reads ──
	w := exportGet(t, member, site.ID, base("daily,pages,utm_source,named_events,events,event_properties", "json"))
	if w.Code != http.StatusOK {
		t.Fatalf("json export: %d %s", w.Code, w.Body.String())
	}
	wantName := fmt.Sprintf(`attachment; filename="pulse-%s-%s-%s.json"`, loaded.Domain, d(day1), d(day3))
	if got := w.Header().Get("Content-Disposition"); got != wantName {
		t.Errorf("Content-Disposition = %q, want %q", got, wantName)
	}
	if got := w.Header().Get("Access-Control-Expose-Headers"); got != "Content-Disposition" {
		t.Errorf("Access-Control-Expose-Headers = %q — the browser would hide the filename", got)
	}
	if got := w.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
	doc := decodeExportJSON(t, w)
	if doc.Timezone != "Europe/Brussels" || doc.Range.From != d(day1) || doc.Range.To != d(day3) || doc.Grain == nil || *doc.Grain != "day" {
		t.Errorf("header = tz %q range %s..%s grain %v", doc.Timezone, doc.Range.From, doc.Range.To, doc.Grain)
	}
	checkRows := func(table string, want ...string) {
		t.Helper()
		got := rowStrings(doc.Tables[table].Rows)
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Errorf("%s rows:\n got  %q\n want %q", table, got, want)
		}
	}
	// Computed from the events above: day1 is s1's one visit (2 pageviews, 5 min apart, no
	// scroll beacon); day3 has no events, so its per-visit cells are NULL, never 0.
	checkRows("daily",
		d(day1)+"|1|1|2|0|300|<nil>|measured",
		d(day2)+"|1|1|1|100|<nil>|<nil>|measured",
		d(day3)+"|0|<nil>|0|<nil>|<nil>|<nil>|measured",
	)
	pages := rowStrings(doc.Tables["pages"].Rows)
	if len(pages) != 2 || !strings.HasPrefix(pages[0], "/|2|2|") || !strings.HasPrefix(pages[1], "/pricing|1|1|") {
		t.Errorf("pages = %q, want / (2 visitors, 2 views) then /pricing — and never the convicted /secret-bot", pages)
	}
	if got := strings.Join(doc.Tables["pages"].Columns, ","); got != "page,visitors,pageviews,bounce_rate,visit_duration" {
		t.Errorf("pages columns = %s", got)
	}
	// JSON carries the stored string untouched.
	if u := rowStrings(doc.Tables["utm_source"].Rows); len(u) != 1 || !strings.HasPrefix(u[0], "=HYPERLINK(1)|1|1|") {
		t.Errorf("utm_source = %q", u)
	}
	checkRows("named_events", "signup|Sign-ups|2|2")
	checkRows("events", "signup|2|2", "download|1|1")
	checkRows("event_properties", "signup|plan|free|1|1", "signup|plan|pro|1|1")
	notes := strings.Join(doc.Notes, "\n")
	for _, want := range []string{"Pulse export for " + loaded.Domain + ".", "Imported history: none in this range.", "Filters: none."} {
		if !strings.Contains(notes, want) {
			t.Errorf("notes lack %q:\n%s", want, notes)
		}
	}

	// ── The dashboard filters, and event_name reaching only the event tables ──
	q := base("pages,events", "json")
	q.Set("filters", "v2:browser|is|Firefox,event_name|is|signup")
	w = exportGet(t, member, site.ID, q)
	if w.Code != http.StatusOK {
		t.Fatalf("filtered export: %d %s", w.Code, w.Body.String())
	}
	doc = decodeExportJSON(t, w)
	checkRows("events", "signup|1|1")
	if p := rowStrings(doc.Tables["pages"].Rows); len(p) != 1 || !strings.HasPrefix(p[0], "/|1|1|") {
		t.Errorf("filtered pages = %q, want only / from the Firefox session (event_name stripped)", p)
	}

	// ── CSV: a zip, README first, formula cells neutralised ──
	w = exportGet(t, member, site.ID, base("pages,utm_source", "csv"))
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/zip" {
		t.Fatalf("csv export: %d %s", w.Code, w.Header().Get("Content-Type"))
	}
	if !strings.HasSuffix(w.Header().Get("Content-Disposition"), `.zip"`) {
		t.Errorf("csv Content-Disposition = %q, want a .zip", w.Header().Get("Content-Disposition"))
	}
	zr, err := zip.NewReader(bytes.NewReader(w.Body.Bytes()), int64(w.Body.Len()))
	if err != nil {
		t.Fatalf("csv export is not a zip: %v", err)
	}
	var names []string
	var utm []byte
	for _, f := range zr.File {
		names = append(names, f.Name)
		if f.Name == "utm_source.csv" {
			rc, _ := f.Open()
			utm, _ = io.ReadAll(rc)
			_ = rc.Close()
		}
	}
	if strings.Join(names, ",") != "README.txt,pages.csv,utm_source.csv" {
		t.Errorf("zip = %v", names)
	}
	recs, err := csv.NewReader(bytes.NewReader(utm)).ReadAll()
	if err != nil || len(recs) != 2 || recs[1][0] != "'=HYPERLINK(1)" {
		t.Errorf("utm_source.csv = %v (%v), want the formula neutralised", recs, err)
	}

	// ── XLSX: Notes first, numbers numeric ──
	w = exportGet(t, member, site.ID, base("daily,pages", "xlsx"))
	if w.Code != http.StatusOK {
		t.Fatalf("xlsx export: %d %s", w.Code, w.Body.String())
	}
	f, err := excelize.OpenReader(bytes.NewReader(w.Body.Bytes()))
	if err != nil {
		t.Fatalf("xlsx export is not a workbook: %v", err)
	}
	if got := strings.Join(f.GetSheetList(), ","); got != "Notes,Daily,Pages" {
		t.Errorf("sheets = %s", got)
	}
	if v, _ := f.GetCellValue("Pages", "B2"); v != "2" {
		t.Errorf("Pages!B2 = %q, want 2", v)
	}
	if v, _ := f.GetCellValue("Daily", "C2"); v != "1" {
		t.Errorf("Daily!C2 (day1 visits, live from its events) = %q, want 1", v)
	}
	if v, _ := f.GetCellValue("Daily", "C4"); v != "" {
		t.Errorf("Daily!C4 (day3 visits, a day with no events) = %q, want a blank cell, never 0", v)
	}
	_ = f.Close()

	// ── One audit row per export, describing it and never its data ──
	if n := countAudit(t, db, org, "site_exported"); n != 4 {
		t.Errorf("site_exported rows = %d, want 4 (json, filtered json, csv, xlsx)", n)
	}
	var raw []byte
	if err := db.DB().QueryRow(`SELECT payload FROM org_audit_log WHERE org_id = $1 AND action = 'site_exported' AND payload->>'format' = 'json' AND payload->>'filtered' = 'true'`, org).Scan(&raw); err != nil {
		t.Fatalf("read the filtered export's audit row: %v", err)
	}
	var payload struct {
		SiteID    string         `json:"site_id"`
		Tables    []string       `json:"tables"`
		From      string         `json:"from"`
		To        string         `json:"to"`
		Grain     *string        `json:"grain"`
		Filtered  bool           `json:"filtered"`
		RowCounts map[string]int `json:"row_counts"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatal(err)
	}
	if payload.SiteID != site.ID || strings.Join(payload.Tables, ",") != "pages,events" || payload.From != d(day1) || payload.To != d(day3) ||
		payload.Grain != nil || !payload.Filtered || payload.RowCounts["pages"] != 1 || payload.RowCounts["events"] != 1 {
		t.Errorf("audit payload = %s", raw)
	}
	if bytes.Contains(raw, []byte("/pricing")) || bytes.Contains(raw, []byte("signup")) {
		t.Errorf("the audit row carries exported data: %s", raw)
	}

	// ── Refusals: a ranked table past a year, and another tenant ──
	q = base("daily,pages", "json")
	q.Set("from", d(day1.AddDate(0, 0, -400)))
	w = exportGet(t, member, site.ID, q)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "only the daily table covers more than a year") {
		t.Errorf("pages over 400 days: %d %s, want a 400 naming the rule", w.Code, w.Body.String())
	}
	foreign := gin.New()
	foreign.Use(setOrg(otherOrg))
	foreign.GET("/sites/:id/export", ExportSiteHandler(db))
	if _, err := db.DB().Exec(`UPDATE sites SET is_public = true WHERE id = $1`, site.ID); err != nil {
		t.Fatal(err)
	}
	if w := exportGet(t, foreign, site.ID, base("pages", "json")); w.Code != http.StatusForbidden {
		t.Errorf("another tenant on a PUBLIC site: %d, want 403 — the export is member-only", w.Code)
	}
	if n := countAudit(t, db, org, "site_exported"); n != 4 {
		t.Errorf("site_exported rows = %d after two refusals, want still 4", n)
	}
}

// TestSiteExportDailyTableReachesPastAYear: period=all over ~420 days — beyond one series
// read's cap — comes back as one contiguous day series stitched from year chunks, and as
// week buckets from one read; the ranked tables refuse the same range.
func TestSiteExportDailyTableReachesPastAYear(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ensurePartitionsBack(t, db, 15)
	gin.SetMode(gin.TestMode)

	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)
	if _, err := db.DB().Exec(`UPDATE sites SET timezone = 'UTC' WHERE id = $1`, site.ID); err != nil {
		t.Fatal(err)
	}
	dbtesting.SetSiteRetention(t, db, site.ID, 24) // * the ~420 days below stay inside it
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM org_audit_log WHERE org_id = $1`, org) })
	first := time.Now().UTC().AddDate(0, 0, -420)
	seedWindowEvents(t, db, site.ID, first, time.Now().UTC().AddDate(0, 0, -1))

	r := gin.New()
	r.Use(setOrg(org))
	r.GET("/sites/:id/export", ExportSiteHandler(db))

	w := exportGet(t, r, site.ID, url.Values{"tables": {"daily"}, "period": {"all"}, "format": {"json"}})
	if w.Code != http.StatusOK {
		t.Fatalf("daily over ~420 days: %d %s", w.Code, w.Body.String())
	}
	doc := decodeExportJSON(t, w)
	if doc.Range.From != first.Format("2006-01-02") {
		t.Errorf("range.from = %s, want the first day of data %s", doc.Range.From, first.Format("2006-01-02"))
	}
	rows := doc.Tables["daily"].Rows
	if len(rows) != 421 {
		t.Errorf("%d day rows, want 421 (every day from the first event to today)", len(rows))
	}
	prev := ""
	for i, row := range rows {
		day := row[0].(string)
		if i > 0 {
			p, _ := time.Parse("2006-01-02", prev)
			if want := p.AddDate(0, 0, 1).Format("2006-01-02"); day != want {
				t.Fatalf("row %d is %s after %s — the chunks left a gap or an overlap", i, day, prev)
			}
		}
		prev = day
	}

	w = exportGet(t, r, site.ID, url.Values{"tables": {"daily"}, "period": {"all"}, "grain": {"week"}, "format": {"json"}})
	if w.Code != http.StatusOK {
		t.Fatalf("weekly over ~420 days: %d %s", w.Code, w.Body.String())
	}
	doc = decodeExportJSON(t, w)
	sum := 0
	for _, row := range doc.Tables["daily"].Rows {
		n, _ := row[3].(json.Number).Int64()
		sum += int(n)
	}
	if sum != 2 {
		t.Errorf("weekly pageviews sum to %d, want the 2 seeded", sum)
	}

	w = exportGet(t, r, site.ID, url.Values{"tables": {"daily,countries"}, "period": {"all"}, "format": {"json"}})
	if w.Code != http.StatusBadRequest {
		t.Errorf("countries over ~420 days: %d, want 400", w.Code)
	}
}
