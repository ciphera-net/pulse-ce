package api

import (
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ciphera-net/pulse-api-go/publicv1"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/dataimport/sourceid"
	"github.com/ciphera/pulse-backend/internal/realtime"
)

// * The public contract for imported history, WITH an import (PULSE-103, M4 gates 1, 3 and 4;
// * design an internal note §3.5a). One test per surface:
// * REST /stats and /breakdown (meta.imported, row instrument), the exports (the X-Pulse-Imported-*
// * headers, JSON row instrument, CSV columns unchanged), and the MCP tools (a top-level imported,
// * per-day and per-row instrument, the §2.3a hedge on and off). Gate 2 — a site with no import is
// * byte-identical to before — is public_contract_golden_test.go.
// *
// * The site is seedSeamAPISite's: UTC, a completed import of D-60..D-11 (source ga4) holding rows
// * on D-30 only — "/shared" and "/imported" on every dimension, 7 visitors / 20 pageviews in its
// * daily total — and three native single-pageview sessions on D-5 ("/shared" twice in Firefox from
// * BE, "/native" once in Safari from NL). The range D-35..D-1 therefore holds imported days
// * D-35..D-11 and Pulse-measured days D-10..D-1.

// contractRange is the query string of the mixed range, and its imported days.
func contractRange() (query, from, through string) {
	return fmt.Sprintf("from=%s&to=%s", seamAPIDay(35), seamAPIDay(1)), seamAPIDay(35), seamAPIDay(11)
}

// contractGet serves one request on r and returns the recorder, failing on a non-200.
func contractGet(t *testing.T, r *gin.Engine, path string) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET %s: %d %s", path, w.Code, w.Body.String())
	}
	return w
}

// importedJSON is a provenance's wire JSON; "" is null.
func importedJSON(included bool, from, through, source, reason string) string {
	q := func(s string) string {
		if s == "" {
			return "null"
		}
		return fmt.Sprintf("%q", s)
	}
	return fmt.Sprintf(`{"included":%t,"from":%s,"through":%s,"source":%s,"reason":%s}`, included, q(from), q(through), q(source), q(reason))
}

func metaImported(t *testing.T, body []byte) string {
	t.Helper()
	var env struct {
		Meta struct {
			Imported json.RawMessage `json:"imported"`
		} `json:"meta"`
	}
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	return string(env.Meta.Imported)
}

// addFirefoxSessions writes n more native single-pageview sessions on "/shared" in Firefox from BE on
// D-4, on top of seedSeamAPISite's two. (The five the tests add were chosen to clear the n≥5 floor,
// removed on 21-10-2026, D8.)
func addFirefoxSessions(t *testing.T, db *database.Client, siteID string, n int) {
	t.Helper()
	at := time.Now().UTC().AddDate(0, 0, -4).Truncate(24 * time.Hour).Add(9 * time.Hour)
	for i := 0; i < n; i++ {
		if _, err := db.DB().Exec(`
			INSERT INTO events (id, site_id, session_id, event_name, path, referrer, country, region, city, browser,
				os, device_type, language, screen_resolution, timestamp, excluded)
			VALUES ($1, $2, $3, 'pageview', '/shared', 'shared.example', 'BE', 'R', 'C', 'Firefox', 'Linux', 'desktop',
				'nl', '1920x1080', $4, false)`,
			uuid.New().String(), siteID, uuid.New().String()[:32], at.Add(time.Duration(i)*time.Minute)); err != nil {
			t.Fatalf("insert event: %v", err)
		}
	}
}

// TestPublicContractRESTStatsCarriesImported: meta.imported on /stats, from the same scope as the
// numbers — included over the mixed range (and the numbers include the imported day), "filtered"
// under a filter (numbers Pulse-measured only, whatever the slice's size), and every string null
// for a range the import does not reach.
//
// MUTATION CHECKS: compute meta.imported from a second scope load or not at all and the included
// case goes red; pass filtered=false to Provenance and the filtered case claims `included`.
func TestPublicContractRESTStatsCarriesImported(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org, site, _ := seedSeamAPISite(t, db)
	addFirefoxSessions(t, db, site.ID, 5)
	r := goldenRouter(db, org, goldenKey(org, site.ID), &mockRealtime{})
	q, from, through := contractRange()
	base := "/api/public/v1/sites/" + site.ID + "/stats?" + q

	w := contractGet(t, r, base)
	if got, want := metaImported(t, w.Body.Bytes()), importedJSON(true, from, through, sourceid.GA4, ""); got != want {
		t.Errorf("/stats meta.imported = %s, want %s", got, want)
	}
	var env publicv1.StatsEnvelope
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		t.Fatal(err)
	}
	// * 3 + 5 native pageviews, plus D-30's 20 imported.
	if env.Data.Pageviews == nil || *env.Data.Pageviews != 8+20 {
		t.Errorf("/stats pageviews = %v, want 28 (8 measured + 20 imported)", env.Data.Pageviews)
	}

	// * Filtered: Pulse-measured only, and the provenance names the days it left out. Firefox has
	// * seven people, and their numbers hold no imported pageview.
	w = contractGet(t, r, base+"&filter=browser==Firefox")
	if got, want := metaImported(t, w.Body.Bytes()), importedJSON(false, from, through, sourceid.GA4, publicv1.ImportedReasonFiltered); got != want {
		t.Errorf("filtered /stats meta.imported = %s, want %s", got, want)
	}
	env = publicv1.StatsEnvelope{}
	_ = json.Unmarshal(w.Body.Bytes(), &env)
	if env.Meta.Suppressed || env.Data.Pageviews == nil || *env.Data.Pageviews != 7 {
		t.Errorf("filtered /stats = %s, want 7 Pulse-measured pageviews, unsuppressed", w.Body.String())
	}

	// * Gate 4, since D8 (21-10-2026): a filter matching one person is published like any other,
	// * and the provenance beside it still says the imported days were left out.
	w = contractGet(t, r, base+"&filter=browser==Safari")
	env = publicv1.StatsEnvelope{}
	_ = json.Unmarshal(w.Body.Bytes(), &env)
	if env.Meta.Suppressed || env.Data.Visitors == nil || *env.Data.Visitors != 1 || env.Data.Pageviews == nil || *env.Data.Pageviews != 1 {
		t.Errorf("a 1-visitor filter = %s, want 1 visitor and 1 pageview, unsuppressed", w.Body.String())
	}
	if got := metaImported(t, w.Body.Bytes()); !strings.Contains(got, `"reason":"filtered"`) {
		t.Errorf("1-visitor filtered /stats meta.imported = %s, want reason filtered", got)
	}

	// * A range the import does not reach: every string null.
	w = contractGet(t, r, fmt.Sprintf("/api/public/v1/sites/%s/stats?from=%s&to=%s", site.ID, seamAPIDay(7), seamAPIDay(1)))
	if got, want := metaImported(t, w.Body.Bytes()), importedJSON(false, "", "", "", ""); got != want {
		t.Errorf("native-only /stats meta.imported = %s, want %s", got, want)
	}

	// * /me, /sites and /realtime never include imported history: the zero value, always present.
	for _, path := range []string{"/api/public/v1/me", "/api/public/v1/sites", "/api/public/v1/sites/" + site.ID + "/realtime"} {
		if got, want := metaImported(t, contractGet(t, r, path).Body.Bytes()), importedJSON(false, "", "", "", ""); got != want {
			t.Errorf("%s meta.imported = %s, want %s", path, got, want)
		}
	}
}

// breakdownRows decodes a /breakdown body into value → instrument.
func breakdownRows(t *testing.T, body []byte) (map[string]string, publicv1.BreakdownEnvelope) {
	t.Helper()
	var env publicv1.BreakdownEnvelope
	if err := json.Unmarshal(body, &env); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	out := map[string]string{}
	for _, row := range env.Data.Rows {
		key := row.Value
		if row.Country != nil {
			key += "|" + *row.Country
		}
		out[key] = row.Instrument
	}
	return out, env
}

// TestPublicContractRESTBreakdownRowsCarryInstrument: every /breakdown row says which instrument
// counted it — measured, imported, or mixed when the key has both — and meta.imported is the
// dimension's own provenance: surface_unsupported when the import holds none of its rows, filtered
// under a filter (every row then measured).
//
// MUTATION CHECKS: drop Instrument from RunBreakdown's rows and every case goes red; take
// DimensionProvenance out for scope.Provenance and the unsupported case claims `included`.
func TestPublicContractRESTBreakdownRowsCarryInstrument(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org, site, _ := seedSeamAPISiteWithout(t, db, "exit_page")
	r := goldenRouter(db, org, goldenKey(org, site.ID), &mockRealtime{})
	q, from, through := contractRange()
	path := func(dim, extra string) string {
		return "/api/public/v1/sites/" + site.ID + "/breakdown?dimension=" + dim + "&" + q + extra
	}

	rows, env := breakdownRows(t, contractGet(t, r, path("page", "")).Body.Bytes())
	want := map[string]string{"/shared": publicv1.InstrumentMixed, "/imported": publicv1.InstrumentImported, "/native": publicv1.InstrumentMeasured}
	if fmt.Sprint(rows) != fmt.Sprint(want) {
		t.Errorf("page rows = %v, want %v", rows, want)
	}
	if got, w := metaImportedOf(env), importedJSON(true, from, through, sourceid.GA4, ""); got != w {
		t.Errorf("page meta.imported = %s, want %s", got, w)
	}

	// * Region rows key on (region, country): the imported regions are their own keys here.
	rows, _ = breakdownRows(t, contractGet(t, r, path("region", "")).Body.Bytes())
	want = map[string]string{"R|BE": publicv1.InstrumentMeasured, "R|NL": publicv1.InstrumentMeasured,
		"R-BE|BE": publicv1.InstrumentImported, "R-DE|DE": publicv1.InstrumentImported}
	if fmt.Sprint(rows) != fmt.Sprint(want) {
		t.Errorf("region rows = %v, want %v", rows, want)
	}

	// * The import holds no exit pages: native rows only, all measured, and the card says why.
	rows, env = breakdownRows(t, contractGet(t, r, path("exit_page", "")).Body.Bytes())
	want = map[string]string{"/shared": publicv1.InstrumentMeasured, "/native": publicv1.InstrumentMeasured}
	if fmt.Sprint(rows) != fmt.Sprint(want) {
		t.Errorf("exit_page rows = %v, want %v", rows, want)
	}
	if got, w := metaImportedOf(env), importedJSON(false, from, through, sourceid.GA4, publicv1.ImportedReasonSurfaceUnsupported); got != w {
		t.Errorf("exit_page meta.imported = %s, want %s", got, w)
	}

	// * Filtered: Pulse-measured rows only.
	rows, env = breakdownRows(t, contractGet(t, r, path("page", "&filter=country==BE")).Body.Bytes())
	if fmt.Sprint(rows) != fmt.Sprint(map[string]string{"/shared": publicv1.InstrumentMeasured}) {
		t.Errorf("filtered page rows = %v, want /shared measured only", rows)
	}
	if got, w := metaImportedOf(env), importedJSON(false, from, through, sourceid.GA4, publicv1.ImportedReasonFiltered); got != w {
		t.Errorf("filtered page meta.imported = %s, want %s", got, w)
	}

	// * Every dimension: every row carries one of the three values.
	for _, dim := range publicv1.BreakdownDimensions() {
		_, env := breakdownRows(t, contractGet(t, r, path(dim, "")).Body.Bytes())
		if len(env.Data.Rows) == 0 {
			t.Errorf("%s: no rows", dim)
		}
		for _, row := range env.Data.Rows {
			switch row.Instrument {
			case publicv1.InstrumentMeasured, publicv1.InstrumentImported, publicv1.InstrumentMixed:
			default:
				t.Errorf("%s row %q has instrument %q", dim, row.Value, row.Instrument)
			}
		}
	}
}

func metaImportedOf(env publicv1.BreakdownEnvelope) string {
	b, _ := json.Marshal(env.Meta.Imported)
	return string(b)
}

// importedHeaders is a response's X-Pulse-Imported-* headers, "Name: value" sorted.
func importedHeaders(h http.Header) string {
	var out []string
	for _, line := range pulseHeaders(h) {
		if strings.HasPrefix(line, goldenAddedHeaderPrefix) {
			out = append(out, line)
		}
	}
	return strings.Join(out, "\n")
}

// TestPublicContractExportsCarryImportedHeaders: every export response — member and API key, JSON
// and CSV — carries X-Pulse-Imported-Included, plus From/Through/Source/Reason when they have a
// value; JSON rows carry instrument (a day by the span, a page by its rows); the CSV columns are
// unchanged; and a filtered key-path pages export reports measured rows only.
//
// MUTATION CHECKS: emit the headers only when included and the filtered and no-import cases go
// red; decide a day's instrument by whether the source reported a row and D-34 reads measured;
// add a CSV column and the header-line assertion goes red.
func TestPublicContractExportsCarryImportedHeaders(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org, site, _ := seedSeamAPISite(t, db)
	addFirefoxSessions(t, db, site.ID, 5)
	r := goldenRouter(db, org, goldenKey(org, site.ID), &mockRealtime{})
	q, from, through := contractRange()
	included := strings.Join([]string{
		"X-Pulse-Imported-From: " + from, "X-Pulse-Imported-Included: true",
		"X-Pulse-Imported-Source: " + sourceid.GA4, "X-Pulse-Imported-Through: " + through,
	}, "\n")

	for _, base := range []string{"/api/public/v1/sites/", "/api/v1/sites/"} {
		for _, format := range []string{"json", "csv"} {
			for _, export := range []string{"daily", "pages"} {
				w := contractGet(t, r, base+site.ID+"/export/"+export+"?"+q+"&format="+format)
				if got := importedHeaders(w.Header()); got != included {
					t.Errorf("%s %s %s headers:\n%s\nwant\n%s", base, export, format, got, included)
				}
				if format != "csv" {
					continue
				}
				header, err := csv.NewReader(bytes.NewReader(w.Body.Bytes())).Read()
				if err != nil {
					t.Fatal(err)
				}
				wantCols := "date,pageviews,visitors,bounce_rate,avg_duration,avg_scroll_depth,avg_visible_duration"
				if export == "pages" {
					wantCols = "path,pageviews"
				}
				if strings.Join(header, ",") != wantCols {
					t.Errorf("%s %s csv columns %v, want %s", base, export, header, wantCols)
				}
			}
		}

		// * Daily JSON: a day inside the span is imported even when the source counted nobody on it
		// * (D-34 has no imported row); the native days are measured.
		var days []struct {
			Date               string   `json:"date"`
			Pageviews          int      `json:"pageviews"`
			Visitors           int      `json:"visitors"`
			BounceRate         *float64 `json:"bounce_rate"`
			AvgDuration        *float64 `json:"avg_duration"`
			AvgScrollDepth     *float64 `json:"avg_scroll_depth"`
			AvgVisibleDuration *float64 `json:"avg_visible_duration"`
			Instrument         string   `json:"instrument"`
		}
		dw := contractGet(t, r, base+site.ID+"/export/daily?"+q+"&format=json")
		if err := json.Unmarshal(dw.Body.Bytes(), &days); err != nil {
			t.Fatal(err)
		}
		byDay := map[string]string{}
		for _, d := range days {
			byDay[d.Date[:10]] = d.Instrument
			rates := []*float64{d.BounceRate, d.AvgDuration, d.AvgScrollDepth, d.AvgVisibleDuration}
			// * D2 on the export: an imported day's rates are not reported (null), never the
			// * 0 an unvisited Pulse-measured day publishes — next to imported visitors, 0 would
			// * claim a bounce rate nobody measured.
			if d.Instrument == publicv1.InstrumentImported {
				for _, v := range rates {
					if v != nil {
						t.Errorf("%s daily %s is imported but reports a rate %v (want null): %+v", base, d.Date[:10], *v, d)
					}
				}
				continue
			}
			// * D8 (21-10-2026): a measured day reports its rates however few visitors it had.
			if d.Visitors > 0 && d.BounceRate == nil {
				t.Errorf("%s daily %s is a measured day with %d visitors and a null bounce rate", base, d.Date[:10], d.Visitors)
			}
		}
		// * The key path keeps the header it always sent, at 0: nothing is withheld.
		if base == "/api/public/v1/sites/" && dw.Header().Get("X-Pulse-Suppressed-Day-Metrics") != "0" {
			t.Errorf("X-Pulse-Suppressed-Day-Metrics = %q, want 0", dw.Header().Get("X-Pulse-Suppressed-Day-Metrics"))
		}
		// * CSV: the same days carry empty rate cells, and the columns do not move.
		recs, err := csv.NewReader(bytes.NewReader(contractGet(t, r, base+site.ID+"/export/daily?"+q+"&format=csv").Body.Bytes())).ReadAll()
		if err != nil {
			t.Fatal(err)
		}
		for _, rec := range recs[1:] {
			if byDay[rec[0]] == publicv1.InstrumentImported && strings.Join(rec[3:], ",") != ",,," {
				t.Errorf("%s daily csv %s is imported but its rate cells are %v (want empty)", base, rec[0], rec[3:])
			}
		}
		for day, want := range map[string]string{
			seamAPIDay(35): publicv1.InstrumentImported, seamAPIDay(34): publicv1.InstrumentImported,
			seamAPIDay(30): publicv1.InstrumentImported, seamAPIDay(11): publicv1.InstrumentImported,
			seamAPIDay(10): publicv1.InstrumentMeasured, seamAPIDay(5): publicv1.InstrumentMeasured,
		} {
			if byDay[day] != want {
				t.Errorf("%s daily %s instrument = %q, want %q", base, day, byDay[day], want)
			}
		}

		// * Pages JSON: the page rows' own instruments.
		var pages []struct {
			Path       string `json:"path"`
			Instrument string `json:"instrument"`
		}
		if err := json.Unmarshal(contractGet(t, r, base+site.ID+"/export/pages?"+q+"&format=json").Body.Bytes(), &pages); err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, p := range pages {
			got[p.Path] = p.Instrument
		}
		want := map[string]string{"/shared": publicv1.InstrumentMixed, "/imported": publicv1.InstrumentImported, "/native": publicv1.InstrumentMeasured}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("%s pages rows %v, want %v", base, got, want)
		}
	}

	// * Gate 4 on the key path: a filtered pages export merges nothing, and so reports
	// * measured rows only; its headers name the days it left out and why.
	w := contractGet(t, r, "/api/public/v1/sites/"+site.ID+"/export/pages?"+q+"&format=json&filter=browser==Firefox")
	var pages []struct {
		Path       string `json:"path"`
		Pageviews  int    `json:"pageviews"`
		Instrument string `json:"instrument"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &pages); err != nil {
		t.Fatal(err)
	}
	if len(pages) != 1 || pages[0].Path != "/shared" || pages[0].Pageviews != 7 || pages[0].Instrument != publicv1.InstrumentMeasured {
		t.Errorf("filtered key pages = %s, want /shared with its 7 Pulse-measured pageviews, measured", w.Body.String())
	}
	wantFiltered := strings.Join([]string{
		"X-Pulse-Imported-From: " + from, "X-Pulse-Imported-Included: false", "X-Pulse-Imported-Reason: filtered",
		"X-Pulse-Imported-Source: " + sourceid.GA4, "X-Pulse-Imported-Through: " + through,
	}, "\n")
	if got := importedHeaders(w.Header()); got != wantFiltered {
		t.Errorf("filtered key pages headers:\n%s\nwant\n%s", got, wantFiltered)
	}
	// * D8 (21-10-2026): a 1-visitor filtered export keeps its row, and the headers say nothing was withheld.
	w = contractGet(t, r, "/api/public/v1/sites/"+site.ID+"/export/pages?"+q+"&format=csv&filter=browser==Safari")
	if w.Header().Get("X-Pulse-Suppressed-Rows") != "0" || strings.TrimSpace(w.Body.String()) != "path,pageviews\n/native,1" {
		t.Errorf("a 1-visitor filtered export = %v %q, want its /native row and 0 rows withheld", w.Header(), w.Body.String())
	}

	// * A range the import does not reach: Included false and nothing else, on every export.
	nq := fmt.Sprintf("from=%s&to=%s", seamAPIDay(7), seamAPIDay(1))
	for _, path := range []string{"/api/public/v1/sites/" + site.ID + "/export/daily?" + nq, "/api/v1/sites/" + site.ID + "/export/pages?" + nq} {
		if got := importedHeaders(contractGet(t, r, path).Header()); got != "X-Pulse-Imported-Included: false" {
			t.Errorf("%s headers %q, want Included false only", path, got)
		}
	}
}

// contractMCPCall calls one tool and decodes its structured output (Content[1], the bytes the
// tool marshalled).
func contractMCPCall(t *testing.T, s *mcp.ClientSession, tool string, args map[string]any) map[string]json.RawMessage {
	t.Helper()
	res, err := s.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil || res.IsError {
		t.Fatalf("%s: %v %+v", tool, err, res)
	}
	var out map[string]json.RawMessage
	if err := json.Unmarshal([]byte(res.Content[1].(*mcp.TextContent).Text), &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestPublicContractMCPToolsCarryImported: the three tools that can include imported history carry
// a top-level imported, and per-day or per-row instrument; with the import's source in
// MCP_EXCLUDED_IMPORT_SOURCES (the §2.3a hedge) they serve Pulse-measured numbers only and say
// surface_excluded, while the REST surface over the same client keeps merging.
//
// MUTATION CHECKS: drop the WithReadSurface mark from addMCPTool and the hedge case merges; reuse
// the breakdown row's `source` for the instrument and the row assertions go red.
func TestPublicContractMCPToolsCarryImported(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org, site, _ := seedSeamAPISite(t, db)
	key := goldenKey(org, site.ID)
	rt := &mockRealtime{}
	session, mr := goldenMCP(t, db, key, rt)
	_, from, through := contractRange()
	args := func(extra map[string]any) map[string]any {
		mr.FlushAll()
		a := map[string]any{"site_id": site.ID, "from": from, "to": seamAPIDay(1)}
		for k, v := range extra {
			a[k] = v
		}
		return a
	}

	out := contractMCPCall(t, session, "get_stats", args(nil))
	if got, want := string(out["imported"]), importedJSON(true, from, through, sourceid.GA4, ""); got != want {
		t.Errorf("get_stats imported = %s, want %s", got, want)
	}
	if string(out["pageviews"]) != "23" {
		t.Errorf("get_stats pageviews = %s, want 23 (3 measured + 20 imported)", out["pageviews"])
	}
	// * Two Firefox people: published since D8 (21-10-2026), not withheld.
	out = contractMCPCall(t, session, "get_stats", args(map[string]any{"filters": []string{"browser==Firefox"}}))
	if got, want := string(out["imported"]), importedJSON(false, from, through, sourceid.GA4, publicv1.ImportedReasonFiltered); got != want ||
		string(out["suppressed"]) != "false" || string(out["pageviews"]) != "2" {
		t.Errorf("filtered get_stats imported = %s suppressed %s pageviews %s, want %s, false and 2", got, out["suppressed"], out["pageviews"], want)
	}

	var days []struct {
		Date       string `json:"date"`
		Instrument string `json:"instrument"`
	}
	out = contractMCPCall(t, session, "get_daily_series", args(nil))
	_ = json.Unmarshal(out["days"], &days)
	byDay := map[string]string{}
	for _, d := range days {
		byDay[d.Date] = d.Instrument
	}
	// * M4-l: a Pulse-measured day carries NO instrument key (absent = measured), so the output stays
	// * valid for a client holding the pre-M4 tool list; only an imported day adds the key.
	if byDay[seamAPIDay(34)] != publicv1.InstrumentImported || byDay[seamAPIDay(11)] != publicv1.InstrumentImported ||
		byDay[seamAPIDay(10)] != "" || byDay[seamAPIDay(5)] != "" {
		t.Errorf("get_daily_series instruments %v, want imported days marked and measured days unmarked", byDay)
	}
	if strings.Contains(string(out["days"]), `"measured"`) {
		t.Errorf("get_daily_series spells out measured; it must be absent: %s", out["days"])
	}
	if got, want := string(out["imported"]), importedJSON(true, from, through, sourceid.GA4, ""); got != want {
		t.Errorf("get_daily_series imported = %s, want %s", got, want)
	}

	var rows []struct {
		Value, Source, Instrument string
	}
	out = contractMCPCall(t, session, "get_breakdown", args(map[string]any{"dimension": "page"}))
	_ = json.Unmarshal(out["rows"], &rows)
	got := map[string]string{}
	for _, r := range rows {
		got[r.Value] = r.Instrument + "/" + r.Source
	}
	want := map[string]string{"/shared": "mixed/" + SourceVisitorSupplied, "/imported": "imported/" + SourceVisitorSupplied, "/native": "/" + SourceVisitorSupplied}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("get_breakdown rows %v, want %v (a measured row carries no instrument)", got, want)
	}
	if strings.Contains(string(out["rows"]), `"measured"`) {
		t.Errorf("get_breakdown spells out measured; it must be absent: %s", out["rows"])
	}

	// * A range that touches no imported day: no imported key at all (M4-l), exactly the pre-M4 shape.
	for _, tool := range []string{"get_stats", "get_daily_series"} {
		mr.FlushAll()
		o := contractMCPCall(t, session, tool, map[string]any{"site_id": site.ID, "from": seamAPIDay(7), "to": seamAPIDay(1)})
		if _, present := o["imported"]; present {
			t.Errorf("%s over native-only days carries imported %s; it must be absent", tool, o["imported"])
		}
	}

	// * The hedge on: MCP serves Pulse-measured numbers and says why; REST is unaffected.
	db.SetMCPExcludedImportSources([]string{sourceid.GA4})
	excluded := importedJSON(false, from, through, sourceid.GA4, publicv1.ImportedReasonSurfaceExcluded)
	out = contractMCPCall(t, session, "get_stats", args(nil))
	if string(out["imported"]) != excluded || string(out["pageviews"]) != "3" {
		t.Errorf("excluded get_stats imported %s pageviews %s, want %s and the 3 measured", out["imported"], out["pageviews"], excluded)
	}
	out = contractMCPCall(t, session, "get_daily_series", args(nil))
	days = nil
	_ = json.Unmarshal(out["days"], &days)
	for _, d := range days {
		if d.Instrument != "" {
			t.Errorf("excluded get_daily_series day %s is %q, want no instrument (Pulse-measured)", d.Date, d.Instrument)
		}
	}
	if string(out["imported"]) != excluded {
		t.Errorf("excluded get_daily_series imported %s, want %s", out["imported"], excluded)
	}
	out = contractMCPCall(t, session, "get_breakdown", args(map[string]any{"dimension": "page"}))
	rows = nil
	_ = json.Unmarshal(out["rows"], &rows)
	if len(rows) != 2 || string(out["imported"]) != excluded {
		t.Errorf("excluded get_breakdown rows %+v imported %s, want the two native pages and %s", rows, out["imported"], excluded)
	}
	r := goldenRouter(db, org, key, rt)
	q, _, _ := contractRange()
	if got := metaImported(t, contractGet(t, r, "/api/public/v1/sites/"+site.ID+"/stats?"+q).Body.Bytes()); got != importedJSON(true, from, through, sourceid.GA4, "") {
		t.Errorf("REST /stats with MCP excluding the source: %s, want included", got)
	}
}

// ─── Gate 1: a client built on the previous shapes ───────────────────────────
//
// Frozen copies of pulse-api-go v0.2.0's publicv1 types (no imported, no instrument), and of the
// export rows as they shipped. A client compiled against them must decode every new body and read
// the same values it reads from the fields it knows.

type (
	v020Range struct {
		From     string `json:"from"`
		To       string `json:"to"`
		Timezone string `json:"timezone"`
		Period   string `json:"period,omitempty"`
	}
	v020Meta struct {
		Range           *v020Range `json:"range,omitempty"`
		Suppressed      bool       `json:"suppressed"`
		MinCellSize     int        `json:"min_cell_size,omitempty"`
		SuppressedRows  *int       `json:"suppressed_rows,omitempty"`
		SuppressedTotal *int       `json:"suppressed_total,omitempty"`
	}
	v020Envelope[T any] struct {
		Data T        `json:"data"`
		Meta v020Meta `json:"meta"`
	}
	v020Me struct {
		Organization struct {
			ID   string  `json:"id"`
			Name *string `json:"name"`
		} `json:"organization"`
		Key struct {
			Name          string     `json:"name"`
			Last4         string     `json:"last4"`
			ExpiresAt     time.Time  `json:"expires_at"`
			ScopeAllSites bool       `json:"scope_all_sites"`
			SiteIDs       []string   `json:"site_ids"`
			LastUsedAt    *time.Time `json:"last_used_at"`
		} `json:"key"`
	}
	v020Site struct {
		ID          string     `json:"id"`
		Slug        string     `json:"slug"`
		Domain      string     `json:"domain"`
		Name        string     `json:"name"`
		Timezone    string     `json:"timezone"`
		LastEventAt *time.Time `json:"last_event_at"`
		CreatedAt   time.Time  `json:"created_at"`
	}
	v020Stats struct {
		Visitors           *int     `json:"visitors"`
		Pageviews          *int     `json:"pageviews"`
		BounceRate         *float64 `json:"bounce_rate"`
		AvgDuration        *float64 `json:"avg_duration"`
		AvgScrollDepth     *float64 `json:"avg_scroll_depth"`
		AvgVisibleDuration *float64 `json:"avg_visible_duration"`
	}
	v020Realtime struct {
		Visitors int `json:"visitors"`
		TopPaths []struct {
			Path     string `json:"path"`
			Visitors int    `json:"visitors"`
		} `json:"top_paths"`
	}
	v020Breakdown struct {
		Dimension string `json:"dimension"`
		Rows      []struct {
			Value     string  `json:"value"`
			Country   *string `json:"country,omitempty"`
			Visitors  int     `json:"visitors"`
			Pageviews int     `json:"pageviews"`
		} `json:"rows"`
	}
	v020DailyRow struct {
		Date               string   `json:"date"`
		Pageviews          int      `json:"pageviews"`
		Visitors           int      `json:"visitors"`
		BounceRate         *float64 `json:"bounce_rate"`
		AvgDuration        *float64 `json:"avg_duration"`
		AvgScrollDepth     *float64 `json:"avg_scroll_depth"`
		AvgVisibleDuration *float64 `json:"avg_visible_duration"`
	}
	v020PageRow struct {
		Path        string   `json:"path"`
		Pageviews   int      `json:"pageviews"`
		Visitors    int      `json:"visitors"`
		BounceRate  *float64 `json:"bounce_rate"`
		AvgDuration *float64 `json:"avg_duration"`
	}
)

// TestPublicContractAPreviousClientDecodesTheNewBodies is gate 1, over real bodies from a site WITH
// an import (every new key populated): each decodes into the v0.2.0 shape, and what that client
// reads re-encodes to exactly the new body minus M4's added keys — the same values, field for field.
//
// MUTATION CHECK: rename or retype any pre-existing field (in pulse-api-go or an export row) and the
// comparison goes red; a decode error fails outright.
func TestPublicContractAPreviousClientDecodesTheNewBodies(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org, site, _ := seedSeamAPISite(t, db)
	rt := &mockRealtime{count: 9, pages: []realtime.PageVisitors{{Path: "/shared", Visitors: 6}}}
	r := goldenRouter(db, org, goldenKey(org, site.ID), rt)
	q, _, _ := contractRange()
	base := "/api/public/v1/sites/" + site.ID

	check := func(path string, old any) {
		t.Helper()
		body := contractGet(t, r, path).Body.Bytes()
		if err := json.Unmarshal(body, old); err != nil {
			t.Fatalf("%s: a v0.2.0 client cannot decode the new body: %v\n%s", path, err, body)
		}
		read, _ := json.Marshal(old)
		want, err := stripJSONPaths(body, goldenAddedKeys)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(read, want) {
			t.Errorf("%s: a v0.2.0 client reads\n %s\nwant\n %s", path, read, want)
		}
	}
	check("/api/public/v1/me", &v020Envelope[v020Me]{})
	check("/api/public/v1/sites", &v020Envelope[[]v020Site]{})
	check(base+"/stats?"+q, &v020Envelope[v020Stats]{})
	check(base+"/stats?"+q+"&filter=browser==Firefox", &v020Envelope[v020Stats]{})
	check(base+"/realtime", &v020Envelope[v020Realtime]{})
	for _, dim := range publicv1.BreakdownDimensions() {
		check(base+"/breakdown?dimension="+dim+"&"+q, &v020Envelope[v020Breakdown]{})
	}
	check(base+"/export/daily?format=json&"+q, &[]v020DailyRow{})
	check(base+"/export/pages?format=json&"+q, &[]v020PageRow{})
	check("/api/v1/sites/"+site.ID+"/export/pages?format=json&"+q, &[]v020PageRow{})
}
