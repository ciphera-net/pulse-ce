package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// These tests pin writeDailyExport — the boundary that keeps the 24-month
// /api/public/v1 export byte-stable across the F10/F11 internal changes:
//
//   - The `date` field stays the historical calendar-date-at-UTC-midnight
//     encoding, NEVER the new offset-carrying instant.
//   - An unmeasured average serialises as 0 (CSV "0.0"), never null — the
//     value this surface has always published.
//   - The key path publishes the same rows as the member path, a 1-visitor day's
//     metrics included (D8, 21-10-2026: the five-visitor floor that withheld them
//     is gone), and keeps the two headers it always sent, now at 0.
//   - The member path sends no X-Pulse-* header, as it never did.
//
// MUTATION CHECK: serialize `stats` directly (dropping dailyExportRow), drop
// zeroWhenNil, null a small day's metrics on the key path again, or stop sending
// the key path's headers, and the corresponding case goes red.
func TestWriteDailyExportContract(t *testing.T) {
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)

	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)
	if _, err := db.DB().Exec(`UPDATE sites SET timezone = 'Europe/Brussels' WHERE id = $1`, site.ID); err != nil {
		t.Fatalf("set timezone: %v", err)
	}
	site.Timezone = "Europe/Brussels"

	// Three closed days as raw events (the day series computes every past day from them since
	// the dashboard rollups were retired, PUL-17 Phase 2): one visitor, six visitors, and six
	// visitors with an UNMEASURED duration (NULL engaged and visible time) that the contract
	// publishes as 0. Every visit is one pageview, so the bounce rate is 100.
	brussels, err := time.LoadLocation("Europe/Brussels")
	if err != nil {
		t.Fatal(err)
	}
	first, _ := time.ParseInLocation("2006-01-02", "2026-07-01", brussels)
	ensurePartitionsBack(t, db, monthsSince(first)+1)
	seed := func(date string, visitors int, avgDur *float64) {
		t.Helper()
		f := func(v float64) *float64 { return &v }
		day, _ := time.ParseInLocation("2006-01-02", date, brussels)
		visible := f(30)
		if avgDur == nil {
			visible = nil
		}
		dbtesting.SeedDayVisits(t, db, site.ID, day.Add(12*time.Hour), dbtesting.DayVisits{
			Visits: visitors, EngagedDuration: avgDur, ScrollDepth: f(55), VisibleDuration: visible,
		})
	}
	dur := 42.0
	seed("2026-07-01", 1, &dur)
	seed("2026-07-02", 6, &dur)
	seed("2026-07-03", 6, nil)

	run := func(format string, keyPath bool) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodGet,
			"/export/daily?from=2026-07-01&to=2026-07-03&format="+format, nil)
		writeDailyExport(c, db, &database.Site{ID: site.ID, Timezone: site.Timezone}, keyPath)
		return w
	}

	csvLine := func(body, day string) string {
		t.Helper()
		for _, l := range strings.Split(body, "\n") {
			if strings.HasPrefix(l, day) {
				return l
			}
		}
		t.Fatalf("no CSV line for %s in:\n%s", day, body)
		return ""
	}

	// ── Member path: contract bytes, no headers ──
	w := run("csv", false)
	if w.Code != http.StatusOK {
		t.Fatalf("member csv: got %d: %s", w.Code, w.Body.String())
	}
	memberBody := w.Body.String()
	if got := csvLine(memberBody, "2026-07-01"); got != "2026-07-01,1,1,100.0,42.0,55.0,30.0" {
		t.Errorf("member csv 1-visitor day = %q", got)
	}
	if got := csvLine(memberBody, "2026-07-03"); got != "2026-07-03,6,6,100.0,0.0,55.0,0.0" {
		t.Errorf("member csv unmeasured day = %q, want avg_duration cell 0.0 (the value this surface has always published)", got)
	}
	for _, h := range []string{"X-Pulse-Min-Cell-Size", "X-Pulse-Suppressed-Day-Metrics"} {
		if w.Header().Get(h) != "" {
			t.Errorf("the member export sent %s; it never has", h)
		}
	}

	// ── Key path: the same rows, the 1-visitor day's metrics kept, the two headers at 0 ──
	w = run("csv", true)
	if body := w.Body.String(); body != memberBody {
		t.Errorf("the key csv differs from the member csv:\n key    %s\n member %s", body, memberBody)
	}
	for h, want := range map[string]string{"X-Pulse-Min-Cell-Size": "0", "X-Pulse-Suppressed-Day-Metrics": "0"} {
		if got := w.Header().Get(h); got != want {
			t.Errorf("%s = %q, want %q", h, got, want)
		}
	}

	// ── JSON: historical date encoding, a 1-visitor day's metric published, 0-for-unmeasured ──
	w = run("json", true)
	var rows []struct {
		Date        string   `json:"date"`
		Visitors    int      `json:"visitors"`
		AvgDuration *float64 `json:"avg_duration"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &rows); err != nil {
		t.Fatalf("unmarshal json export: %v\n%s", err, w.Body.String())
	}
	// One row per day, the 1-visitor day included: a row dropped from the key path would
	// otherwise leave the checks below with nothing to check.
	if len(rows) != 3 {
		t.Fatalf("key json: %d rows, want 3 (one per day):\n%s", len(rows), w.Body.String())
	}
	seen := map[string]bool{}
	for _, r := range rows {
		if !strings.HasSuffix(r.Date, "T00:00:00Z") || len(r.Date) < 10 {
			t.Errorf("json date = %q — the export's date is a calendar day encoded at UTC midnight, never the offset-carrying instant", r.Date)
			continue
		}
		seen[r.Date[:10]] = true
		switch r.Date[:10] {
		case "2026-07-01":
			if r.Visitors != 1 || r.AvgDuration == nil || *r.AvgDuration != 42 {
				t.Errorf("key json 1-visitor day: visitors %d, avg_duration %v, want 1 and 42", r.Visitors, r.AvgDuration)
			}
		case "2026-07-03":
			if r.AvgDuration == nil || *r.AvgDuration != 0 {
				t.Errorf("key json unmeasured day avg_duration = %v, want 0 (contract value)", r.AvgDuration)
			}
		}
	}
	for _, day := range []string{"2026-07-01", "2026-07-02", "2026-07-03"} {
		if !seen[day] {
			t.Errorf("key json has no row for %s", day)
		}
	}
}
