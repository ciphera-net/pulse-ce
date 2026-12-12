package daystate_test

import (
	"context"
	"database/sql"
	"math"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
	"github.com/ciphera/pulse-backend/internal/database"
)

// PULSE-236 B1 (plan §9.1): the Pages table merged from per-day state (ds_path + ds_page,
// MergePagesTableSQL) must equal the raw ClickHouse Pages table (chdash.GetPagesTableCH) over the
// same multi-day range, for a fixture with no session crossing the site-local midnight (a
// crossing session is split per day by design, plan §4.2.3 / §4.3, so there the raw multi-day
// statement is not the oracle).
func TestBuildAndMergePagesTableEquivalence(t *testing.T) {
	addr := dsAddr(t)
	db := dsDB(t)
	dsApplySchema(t, db)

	siteID := uuid.New().String()
	loc := mustLoc(t, "Europe/Brussels")
	day1 := time.Date(2026, 3, 11, 0, 0, 0, 0, loc)
	day2 := day1.AddDate(0, 0, 1)

	events := []rawEvent{
		// Day 1, session a: two visits (> 30 min apart). Visit 1 /landing → /pricing, measured and
		// scrolled; visit 2 a lone /landing with nothing measured.
		{sessionID: "pt1-a", visitorID: "v1", path: "/landing", ts: day1.Add(9 * time.Hour), engagedDuration: ptr(30.0), scrollDepth: ptr(int16(80))},
		{sessionID: "pt1-a", visitorID: "v1", eventName: "signup", path: "/pricing", ts: day1.Add(9*time.Hour + 30*time.Second)},
		{sessionID: "pt1-a", visitorID: "v1", path: "/pricing", ts: day1.Add(9*time.Hour + 60*time.Second), engagedDuration: ptr(20.0), scrollDepth: ptr(int16(40))},
		{sessionID: "pt1-a", visitorID: "v1", path: "/landing", ts: day1.Add(10 * time.Hour)},
		// Day 1, session b: one-pageview visit (entry bounce), legacy (no visitor_id).
		{sessionID: "pt1-b", path: "/docs", ts: day1.Add(11 * time.Hour), engagedDuration: ptr(7.0), scrollDepth: ptr(int16(55))},
		// Day 2: v1 returns (one visitor across both days — the union uniqExactMerge must get right).
		{sessionID: "pt2-a", visitorID: "v1", path: "/pricing", ts: day2.Add(9 * time.Hour), engagedDuration: ptr(12.0)},
		{sessionID: "pt2-a", visitorID: "v1", path: "/landing", ts: day2.Add(9*time.Hour + 40*time.Second), engagedDuration: ptr(9.0), scrollDepth: ptr(int16(100))},
		// Day 2, session c: a page with no measurement at all (NULL averages).
		{sessionID: "pt2-c", visitorID: "v2", path: "/about", ts: day2.Add(12 * time.Hour)},
		// Day 2, session d: a three-page visit, so entries and exits differ per path (/docs is
		// entered and not left, /pricing left and not entered) — without it every path in this
		// fixture had entries == exits and a swapped exit column passed unnoticed.
		{sessionID: "pt2-d", visitorID: "v3", path: "/docs", ts: day2.Add(14 * time.Hour), engagedDuration: ptr(4.0)},
		{sessionID: "pt2-d", visitorID: "v3", path: "/about", ts: day2.Add(14*time.Hour + 30*time.Second), engagedDuration: ptr(6.0)},
		{sessionID: "pt2-d", visitorID: "v3", path: "/pricing", ts: day2.Add(14*time.Hour + 60*time.Second)},
		// Day 1, session e: a page never measured anywhere — its time on page and scroll stay NULL.
		{sessionID: "pt1-e", visitorID: "v4", path: "/contact", ts: day1.Add(15 * time.Hour)},
	}
	dsSeed(t, db, siteID, events)
	dsSetWatermark(t, db, 3000)

	res1 := buildDay(t, db, siteID, day1, loc)
	res2 := buildDay(t, db, siteID, day2, loc)
	days := []time.Time{day1, day2}
	gens := []uint64{res1.Generation, res2.Generation}

	chClient := dsChClient(t, addr)
	end := day2.AddDate(0, 0, 1).Add(-time.Microsecond)
	in := database.TodaySinglePassInput{
		SiteID: siteID, StartDate: day1, EndDate: end, Timezone: loc.String(), Loc: loc,
		SeriesEnd: end, Limit: 100, CountryLimit: 250, GoalsLimit: 100,
	}

	for _, limit := range []int{100, 2} {
		raw, err := chClient.GetPagesTableCH(context.Background(), in, time.Now(), 2*time.Second, "", nil, limit)
		if err != nil {
			t.Fatalf("raw GetPagesTableCH(limit %d): %v", limit, err)
		}
		got := mergePagesTable(t, db, siteID, days, gens, uint32(limit))
		if len(raw) == 0 {
			t.Fatalf("limit %d: raw oracle returned no rows — the fixture no longer exercises this", limit)
		}
		if len(got) != len(raw) {
			t.Fatalf("limit %d: merged %d rows, raw %d", limit, len(got), len(raw))
		}
		for i := range raw {
			r, g := raw[i], got[i]
			if r.Path != g.Path || r.Pageviews != g.Pageviews || r.Visitors != g.Visitors || r.Entries != g.Entries || r.Exits != g.Exits {
				t.Errorf("limit %d row %d: raw %s pv=%d vis=%d ent=%d ext=%d, merged %s pv=%d vis=%d ent=%d ext=%d", limit, i,
					r.Path, r.Pageviews, r.Visitors, r.Entries, r.Exits, g.Path, g.Pageviews, g.Visitors, g.Entries, g.Exits)
			}
			for _, f := range []struct {
				name string
				a, b *float64
			}{{"exit_rate", r.ExitRate, g.ExitRate}, {"avg_time_on_page", r.AvgTimeOnPage, g.AvgTimeOnPage},
				{"entry_bounce_rate", r.EntryBounceRate, g.EntryBounceRate}, {"avg_scroll_depth", r.AvgScrollDepth, g.AvgScrollDepth}} {
				if (f.a == nil) != (f.b == nil) {
					t.Errorf("limit %d row %d (%s) %s: raw nil=%v, merged nil=%v (NULL must match NULL)", limit, i, r.Path, f.name, f.a == nil, f.b == nil)
					continue
				}
				if f.a != nil && math.Abs(*f.a-*f.b) > 1e-9*math.Max(1, math.Abs(*f.a)) {
					t.Errorf("limit %d row %d (%s) %s: raw %v, merged %v", limit, i, r.Path, f.name, *f.a, *f.b)
				}
			}
		}
	}

	// Fixture sanity: the edges the comparison relies on are really present.
	all := mergePagesTable(t, db, siteID, days, gens, 100)
	byPath := map[string]*database.PageTableRow{}
	for _, r := range all {
		byPath[r.Path] = r
	}
	if r := byPath["/landing"]; r == nil || r.Visitors != 1 || r.Pageviews != 3 {
		t.Errorf("fixture: /landing must be 3 pageviews from ONE visitor across two days, got %+v", r)
	}
	if r := byPath["/about"]; r == nil || r.AvgScrollDepth != nil {
		t.Errorf("fixture: /about must have NULL scroll, got %+v", r)
	}
	if r := byPath["/contact"]; r == nil || r.AvgTimeOnPage != nil || r.AvgScrollDepth != nil {
		t.Errorf("fixture: /contact must have NULL time on page and scroll, got %+v", r)
	}
	if r := byPath["/docs"]; r == nil || r.Entries != 2 || r.Exits != 1 {
		t.Errorf("fixture: /docs must have 2 entries and 1 exit (entries != exits), got %+v", r)
	}
}

func mergePagesTable(t *testing.T, db *sql.DB, siteID string, days []time.Time, gens []uint64, limit uint32) []*database.PageTableRow {
	t.Helper()
	rows, err := db.QueryContext(context.Background(), daystate.MergePagesTableSQL(),
		chdriver.Named("site_id", siteID), chdriver.Named("days", utcDays(days)), chdriver.Named("generations", gens), chdriver.Named("limit_n", limit))
	if err != nil {
		t.Fatalf("MergePagesTableSQL: %v", err)
	}
	defer rows.Close()
	out, err := database.ScanPagesTableRows(rows)
	if err != nil {
		t.Fatalf("MergePagesTableSQL scan: %v", err)
	}
	return out
}
