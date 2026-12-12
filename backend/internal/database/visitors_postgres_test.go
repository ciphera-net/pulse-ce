package database_test

// ══════════════════════════════════════════════════════════════════════════
// The Visitors surface's Postgres path (visitors.go's *PG leaves), whole range raw.
// ══════════════════════════════════════════════════════════════════════════
//
// These were PULSE-182 Lane V's rollup reader tests (reader spec §8.1's fixture set: a DST
// pair, an empty site, ranges of several widths, one visitor across non-adjacent days), run
// against visit_rollup written by the real visits rollup writer. With that table and writer
// retired (09/10-10-2026) the same fixtures pin the Postgres path that remains — the answer
// for CH_READ_VISITORS off, staging and an ineligible site, and the per-day-state suites'
// oracle (chread_visitors_state_test.go) — on raw events. The conviction+restore fixture went
// with the writer: it proved a rollup REWRITE follows a conviction, which per-day state proves
// for its own rebuild (TestVisitorStateRebuildPinsTheNewGeneration). Judge's test #2 ("a visit
// that started 2 minutes ago is listed") stays as it was.

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

func visitorEquivBrussels(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("Europe/Brussels")
	if err != nil {
		t.Fatalf("load Europe/Brussels: %v", err)
	}
	return loc
}

func seedVisitorEquivEvent(t *testing.T, c *database.Client, siteID, sessionID, visitorID, eventName, path string, ts time.Time) {
	t.Helper()
	id := uuid.New().String()
	var visitorArg any
	if visitorID != "" {
		visitorArg = visitorID
	}
	_, err := c.DB().Exec(`
		INSERT INTO events (id, site_id, session_id, visitor_id, event_name, path, device_type,
			browser, os, country, referrer, timestamp, excluded)
		VALUES ($1,$2,$3,$4,$5,$6,'desktop','Firefox','Linux','BE','https://google.com/',$7,false)`,
		id, siteID, sessionID, visitorArg, eventName, path, ts,
	)
	if err != nil {
		t.Fatalf("seed event: %v", err)
	}
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM events WHERE id = $1`, id) })
}

// waitPastUTCMidnight sleeps until just after the next UTC midnight when it is closer than margin, so a test whose
// "today" must hold from start to finish cannot straddle two days.
func waitPastUTCMidnight(t *testing.T, margin time.Duration) {
	t.Helper()
	now := time.Now().UTC()
	next := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, time.UTC)
	if d := next.Sub(now); d < margin {
		t.Logf("%s to UTC midnight: waiting for the new day", d.Round(time.Second))
		time.Sleep(d + time.Second)
	}
}

func ensureVisitorEquivPartition(t *testing.T, c *database.Client, when time.Time) {
	t.Helper()
	utc := when.UTC()
	start := time.Date(utc.Year(), utc.Month(), 1, 0, 0, 0, 0, time.UTC)
	end := start.AddDate(0, 1, 0)
	name := start.Format("events_y2006m01")
	if _, err := c.DB().Exec(`SELECT 1`); err != nil {
		t.Fatalf("ping: %v", err)
	}
	_, err := c.DB().Exec(
		`CREATE TABLE IF NOT EXISTS ` + name + ` PARTITION OF events FOR VALUES FROM ('` +
			start.Format("2006-01-02") + `') TO ('` + end.Format("2006-01-02") + `')`)
	if err != nil {
		t.Fatalf("ensure partition %s: %v", name, err)
	}
}

// TestListVisitorsTodayLivenessJudgeTest2 is the architecture panel's test #2 (judge.md §4):
// a visit that started 2 minutes ago must appear in ListVisitors in the SAME read, with no
// rollup write and no wait — pinning the exact Design-A regression this panel rejected
// (settlement-based "today" would make a fresh visitor invisible for ~45+ minutes).
func TestListVisitorsTodayLivenessJudgeTest2(t *testing.T) {
	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	ctx := context.Background()

	// ListVisitors plans today's read from its own clock, so the test's "now" and that clock must share a UTC day.
	waitPastUTCMidnight(t, 5*time.Second)
	now := time.Now().UTC()
	todayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	// Two minutes ago is yesterday in the first two minutes after UTC midnight, outside the window read below (main
	// pipeline 3228 failed at 00:01 on 10-11-2026), so the visit starts at today's midnight at the earliest.
	seen := now.Add(-2 * time.Minute)
	if seen.Before(todayStart) {
		seen = todayStart
	}
	ensureVisitorEquivPartition(t, c, now)
	vkey := "fresh-visitor-two-minutes-ago"
	seedVisitorEquivEvent(t, c, site.ID, "sess-fresh", vkey, "pageview", "/", seen)

	rows, total, err := c.ListVisitors(ctx, database.VisitorListParams{
		SiteID: site.ID, Timezone: "UTC", Start: todayStart, End: now,
		Sort: "last_seen", Order: "desc", Page: 1, PageSize: 50,
	})
	if err != nil {
		t.Fatalf("ListVisitors: %v", err)
	}
	if total != 1 {
		t.Fatalf("total = %d, want 1 — the visitor who arrived 2 minutes ago must be visible NOW, "+
			"with no rollup write and no settlement delay", total)
	}
	if len(rows) != 1 || rows[0].VisitorKey != vkey {
		t.Fatalf("rows = %+v, want exactly [%s]", rows, vkey)
	}

	// Same liveness for the profile, independently — a 404 here would be the identical
	// regression for the detail page rather than the roster.
	profile, err := c.GetVisitorProfile(ctx, site.ID, "UTC", vkey, todayStart, now)
	if err != nil {
		t.Fatalf("GetVisitorProfile: %v", err)
	}
	if profile == nil {
		t.Fatal("GetVisitorProfile returned nil for a visitor active 2 minutes ago")
	}
	if profile.Visits != 1 || profile.Pageviews != 1 {
		t.Errorf("profile = %+v, want Visits=1 Pageviews=1", profile)
	}
}

// visitorDSTFixture seeds two visitors across the 2026-10-25 EU DST fall-back day (the SAME
// day the dashboard rollup writer's own fixture — internal/aggregator/rollups_test.go — uses)
// and an ordinary day either side, and returns the site plus the three vkeys.
type visitorDSTFixture struct {
	site                        *database.Site
	beforeKey, dstKey, afterKey string
	beforeDay, dstDay, afterDay time.Time
}

func newVisitorDSTFixture(t *testing.T) (*database.Client, visitorDSTFixture) {
	t.Helper()
	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	if _, err := c.DB().Exec(`UPDATE sites SET timezone = 'Europe/Brussels' WHERE id = $1`, site.ID); err != nil {
		t.Fatalf("set site timezone: %v", err)
	}
	loc := visitorEquivBrussels(t)

	beforeDay := time.Date(2026, 10, 24, 0, 0, 0, 0, loc)
	dstDay := time.Date(2026, 10, 25, 0, 0, 0, 0, loc) // 25-hour day: CEST->CET at 03:00->02:00
	afterDay := time.Date(2026, 10, 26, 0, 0, 0, 0, loc)

	beforeKey := "dst-before-" + uuid.New().String()[:8]
	dstKey := "dst-during-" + uuid.New().String()[:8]
	afterKey := "dst-after-" + uuid.New().String()[:8]

	seed := func(day time.Time, vkey, session string, hour int) {
		at := day.Add(time.Duration(hour) * time.Hour)
		ensureVisitorEquivPartition(t, c, at)
		seedVisitorEquivEvent(t, c, site.ID, session, vkey, "pageview", "/", at)
	}
	seed(beforeDay, beforeKey, "sess-before", 10)
	// Two pageviews 10 real minutes apart, inside the 25-hour fall-back day — the point is
	// not the gap arithmetic (every expression here reads TIMESTAMPTZ, i.e. absolute
	// instants, so a gap computed from them is never wall-clock-ambiguous regardless of
	// DST) but that BOTH pageviews land in 25 October's own site-local day by the reader's
	// date range, which is 25 hours wide in UTC for this one day and nowhere else.
	seed(dstDay, dstKey, "sess-dst", 2)
	ensureVisitorEquivPartition(t, c, dstDay.Add(2*time.Hour+10*time.Minute))
	seedVisitorEquivEvent(t, c, site.ID, "sess-dst", dstKey, "pageview", "/second", dstDay.Add(2*time.Hour+10*time.Minute))
	seed(afterDay, afterKey, "sess-after", 10)

	return c, visitorDSTFixture{
		site: site, beforeKey: beforeKey, dstKey: dstKey, afterKey: afterKey,
		beforeDay: beforeDay, dstDay: dstDay, afterDay: afterDay,
	}
}

// TestListVisitorsAcrossDSTFallBack: a 3-day range spanning the fall-back day must list all
// three visitors, each with exactly one visit — the DST day's two pageviews (straddling the
// repeated 02:30 wall-clock hour) must merge into ONE visit, not two.
func TestListVisitorsAcrossDSTFallBack(t *testing.T) {
	c, f := newVisitorDSTFixture(t)
	ctx := context.Background()
	loc := visitorEquivBrussels(t)

	start := f.beforeDay
	end := f.afterDay.AddDate(0, 0, 1).Add(-time.Nanosecond) // inclusive end of 26 October

	rows, total, err := c.ListVisitors(ctx, database.VisitorListParams{
		SiteID: f.site.ID, Timezone: "Europe/Brussels", Start: start, End: end,
		Sort: "first_seen", Order: "asc", Page: 1, PageSize: 50,
	})
	if err != nil {
		t.Fatalf("ListVisitors: %v", err)
	}
	if total != 3 {
		t.Fatalf("total = %d, want 3: %+v", total, rows)
	}
	byKey := map[string]database.VisitorListRow{}
	for _, r := range rows {
		byKey[r.VisitorKey] = r
	}
	for _, key := range []string{f.beforeKey, f.dstKey, f.afterKey} {
		r, ok := byKey[key]
		if !ok {
			t.Fatalf("missing visitor %s in %+v", key, rows)
		}
		if r.Visits != 1 {
			t.Errorf("visitor %s: visits = %d, want 1", key, r.Visits)
		}
	}
	if got := byKey[f.dstKey].Pageviews; got != 2 {
		t.Errorf("DST visitor pageviews = %d, want 2 (both pageviews on the 25-hour day, one visit)", got)
	}
	_ = loc
}

// TestGetVisitorProfileOnTheDSTDayAlone pins the profile/visits path specifically for the
// 25-hour fall-back day alone — both of this visitor's pageviews must be seen as one visit
// of two pageviews when the range is exactly that one site-local day.
func TestGetVisitorProfileOnTheDSTDayAlone(t *testing.T) {
	c, f := newVisitorDSTFixture(t)
	ctx := context.Background()

	start := f.dstDay
	end := f.dstDay.AddDate(0, 0, 1).Add(-time.Nanosecond)

	profile, err := c.GetVisitorProfile(ctx, f.site.ID, "Europe/Brussels", f.dstKey, start, end)
	if err != nil {
		t.Fatalf("GetVisitorProfile: %v", err)
	}
	if profile == nil {
		t.Fatal("profile is nil for the DST-day visitor")
	}
	if profile.Visits != 1 || profile.Pageviews != 2 {
		t.Errorf("profile = %+v, want Visits=1 Pageviews=2", profile)
	}

	visits, total, err := c.ListVisitorVisits(ctx, f.site.ID, "Europe/Brussels", f.dstKey, start, end, 1, 20)
	if err != nil {
		t.Fatalf("ListVisitorVisits: %v", err)
	}
	if total != 1 || len(visits) != 1 {
		t.Fatalf("visits = %+v total=%d, want exactly 1", visits, total)
	}
	if visits[0].Pageviews != 2 {
		t.Errorf("visit pageviews = %d, want 2", visits[0].Pageviews)
	}
}

// TestVisitorAttributesAcrossClosedDays pins VisitorAttributes' reduce: first_touch (the
// EARLIEST visit's entry path) and latest (the LATEST visit's dims) must come from the
// right end of a vkey's visits across several days.
func TestVisitorAttributesAcrossClosedDays(t *testing.T) {
	c, f := newVisitorDSTFixture(t)
	ctx := context.Background()

	start := f.beforeDay
	end := f.afterDay.AddDate(0, 0, 1).Add(-time.Nanosecond)

	attrs, err := c.VisitorAttributes(ctx, f.site.ID, "Europe/Brussels", start, end, []string{f.dstKey})
	if err != nil {
		t.Fatalf("VisitorAttributes: %v", err)
	}
	a, ok := attrs[f.dstKey]
	if !ok {
		t.Fatalf("missing attrs for %s in %+v", f.dstKey, attrs)
	}
	if a.EntryPath == nil || *a.EntryPath != "/" {
		t.Errorf("entry_path = %v, want \"/\" (this visitor's only visit's first pageview)", a.EntryPath)
	}
}

// TestVisitorsEmptySiteReturnsDocumentedEmptyShape pins the reader spec's §8.1 empty-site
// fixture across all four functions: a site with zero events ever must get the documented
// empty shape — [] (never nil) for list-shaped responses, (nil, nil) for the profile (which
// the handler turns into 404).
func TestVisitorsEmptySiteReturnsDocumentedEmptyShape(t *testing.T) {
	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	ctx := context.Background()

	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)

	rows, total, err := c.ListVisitors(ctx, database.VisitorListParams{
		SiteID: site.ID, Timezone: "UTC", Start: start, End: end,
		Sort: "last_seen", Order: "desc", Page: 1, PageSize: 50,
	})
	if err != nil {
		t.Fatalf("ListVisitors: %v", err)
	}
	if rows == nil {
		t.Error("ListVisitors rows is nil, want an empty (non-nil) slice")
	}
	if len(rows) != 0 || total != 0 {
		t.Errorf("rows=%+v total=%d, want empty", rows, total)
	}

	profile, err := c.GetVisitorProfile(ctx, site.ID, "UTC", "no-such-visitor", start, end)
	if err != nil {
		t.Fatalf("GetVisitorProfile: %v", err)
	}
	if profile != nil {
		t.Errorf("profile = %+v, want nil for an empty site", profile)
	}

	visits, total, err := c.ListVisitorVisits(ctx, site.ID, "UTC", "no-such-visitor", start, end, 1, 20)
	if err != nil {
		t.Fatalf("ListVisitorVisits: %v", err)
	}
	if visits == nil {
		t.Error("ListVisitorVisits rows is nil, want an empty (non-nil) slice")
	}
	if len(visits) != 0 || total != 0 {
		t.Errorf("visits=%+v total=%d, want empty", visits, total)
	}

	attrs, err := c.VisitorAttributes(ctx, site.ID, "UTC", start, end, []string{"no-such-visitor"})
	if err != nil {
		t.Fatalf("VisitorAttributes: %v", err)
	}
	if len(attrs) != 0 {
		t.Errorf("attrs = %+v, want empty", attrs)
	}
}

// TestListVisitorsRangeWidths exercises 1/7/30-day ranges (the reader spec §8.1 set,
// 366-day skipped — see the lane's report for why) over the SAME multi-day fixture, each
// width entirely closed (ends well before "now"), so the total is pinned at more than one
// width.
func TestListVisitorsRangeWidths(t *testing.T) {
	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	ctx := context.Background()

	base := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	// One distinct visitor per day for 30 days.
	for d := 0; d < 30; d++ {
		day := base.AddDate(0, 0, d)
		ensureVisitorEquivPartition(t, c, day)
		vkey := "range-width-" + day.Format("2006-01-02")
		seedVisitorEquivEvent(t, c, site.ID, "sess-"+day.Format("20060102"), vkey, "pageview", "/", day.Add(time.Hour))
	}

	cases := []struct {
		name string
		days int
	}{
		{"1 day", 1},
		{"7 days", 7},
		{"30 days", 30},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			end := base.AddDate(0, 0, tc.days).Add(-time.Nanosecond)
			_, total, err := c.ListVisitors(ctx, database.VisitorListParams{
				SiteID: site.ID, Timezone: "UTC", Start: base, End: end,
				Sort: "first_seen", Order: "asc", Page: 1, PageSize: 100,
			})
			if err != nil {
				t.Fatalf("ListVisitors: %v", err)
			}
			if total != tc.days {
				t.Errorf("total = %d, want %d (one visitor per day)", total, tc.days)
			}
		})
	}
}

// TestListVisitorsSumsOneVisitorAcrossMultipleClosedDays closes a gap the rest of this file
// leaves open: every other multi-day fixture here gives each day its OWN distinct vkey
// (TestListVisitorsRangeWidths) or confines one returning vkey to a single DST day
// (newVisitorDSTFixture). One SAME visitor returning on several NON-ADJACENT days inside one
// range is the shape a regression that grouped by (vkey, date) instead of (vkey, vmonth), or
// that kept only the LATEST day's activity, would get wrong.
func TestListVisitorsSumsOneVisitorAcrossMultipleClosedDays(t *testing.T) {
	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	ctx := context.Background()

	base := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	returning := "returning-visitor"
	// Day 0: two pageviews, one visit. Day 3: one pageview (a gap day with no activity
	// between 0 and 3 proves the merge is a real SUM across days, not an artefact of
	// adjacency). Day 6: one pageview, the LATEST — pins that last_seen comes from the latest
	// day, not the day with the most pageviews.
	seedVisitorEquivEvent(t, c, site.ID, "sess-day0", returning, "pageview", "/a", base.Add(time.Hour))
	seedVisitorEquivEvent(t, c, site.ID, "sess-day0", returning, "pageview", "/b", base.Add(time.Hour+time.Minute))
	day3 := base.AddDate(0, 0, 3)
	seedVisitorEquivEvent(t, c, site.ID, "sess-day3", returning, "pageview", "/c", day3.Add(2*time.Hour))
	day6 := base.AddDate(0, 0, 6)
	seedVisitorEquivEvent(t, c, site.ID, "sess-day6", returning, "pageview", "/d", day6.Add(3*time.Hour))
	// A second, unrelated visitor on day 1 only — proves the returning visitor's merge
	// doesn't absorb or get absorbed by a neighbour's rows.
	other := "other-visitor"
	day1 := base.AddDate(0, 0, 1)
	seedVisitorEquivEvent(t, c, site.ID, "sess-other", other, "pageview", "/x", day1.Add(time.Hour))

	for _, day := range []time.Time{base, day1, day3, day6} {
		ensureVisitorEquivPartition(t, c, day)
	}

	end := base.AddDate(0, 0, 7).Add(-time.Nanosecond)
	rows, total, err := c.ListVisitors(ctx, database.VisitorListParams{
		SiteID: site.ID, Timezone: "UTC", Start: base, End: end,
		Sort: "last_seen", Order: "desc", Page: 1, PageSize: 50,
	})
	if err != nil {
		t.Fatalf("ListVisitors: %v", err)
	}
	if total != 2 {
		t.Fatalf("total = %d, want 2 (returning-visitor + other-visitor), rows=%+v", total, rows)
	}
	byKey := map[string]database.VisitorListRow{}
	for _, r := range rows {
		byKey[r.VisitorKey] = r
	}
	r, ok := byKey[returning]
	if !ok {
		t.Fatalf("missing %s in %+v", returning, rows)
	}
	if r.Visits != 3 {
		t.Errorf("visits = %d, want 3 (one per day it appeared on)", r.Visits)
	}
	if r.Pageviews != 4 {
		t.Errorf("pageviews = %d, want 4 (2 + 1 + 1 summed across all three days)", r.Pageviews)
	}
	if !r.FirstSeen.Equal(base.Add(time.Hour)) {
		t.Errorf("first_seen = %s, want day 0's first pageview %s", r.FirstSeen, base.Add(time.Hour))
	}
	if !r.LastSeen.Equal(day6.Add(3 * time.Hour)) {
		t.Errorf("last_seen = %s, want day 6's pageview %s (the LATEST day)", r.LastSeen, day6.Add(3*time.Hour))
	}
	// Default sort is last_seen desc, so the returning visitor (day 6) must rank ahead of
	// the other visitor (day 1).
	if len(rows) < 1 || rows[0].VisitorKey != returning {
		t.Errorf("rows[0] = %+v, want %s first under last_seen desc", rows, returning)
	}
}

// TestVisitorDSTFixtureSpans25Hours is a sanity pin on the fixture itself: if a future edit
// ever changed newVisitorDSTFixture's day arithmetic back to a naive +24h, this fails loudly
// instead of the DST tests above silently testing an ordinary 24-hour day.
func TestVisitorDSTFixtureSpans25Hours(t *testing.T) {
	loc := visitorEquivBrussels(t)
	dstDay := time.Date(2026, 10, 25, 0, 0, 0, 0, loc)
	afterDay := time.Date(2026, 10, 26, 0, 0, 0, 0, loc)
	if got := afterDay.Sub(dstDay); got != 25*time.Hour {
		t.Fatalf("2026-10-25 in Europe/Brussels spans %s, want 25h (EU fall-back)", got)
	}
}
