package database_test

import (
	"context"
	"sort"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// TestPageDailyDayRoutesThroughClickHouse (PULSE-333): with the page_daily surface on, the
// page_daily writer's day read (database.ComputePageDailyDay) comes from ClickHouse
// (PageDailyDayCHSQL) and must equal the Postgres row source and the hand-computed rows: per path,
// visible pageviews and distinct sessions; custom events, excluded, NULL-excluded and convicted
// rows never count; the day is [start, end): a pageview AT the start counts, one AT the end and
// one the day before do not.
func TestPageDailyDayRoutesThroughClickHouse(t *testing.T) {
	c, siteID := rrSetup(t)
	cc := chClient(t)
	ctx := context.Background()
	day := rrDayStart(2)
	end := day.AddDate(0, 0, 1)
	at := func(h, m int) time.Time { return day.Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute) }
	ev := func(session, name, path string, ts time.Time) string {
		return rrSeedEvent(t, c, siteID, rrEvent{sessionID: session, visitorID: session, eventName: name, path: path, ts: ts})
	}
	ev(hexKey("s1"), "pageview", "/a", at(1, 0))
	ev(hexKey("s1"), "pageview", "/a", at(1, 5)) // same session twice: 2 pageviews, 1 visitor
	ev(hexKey("s2"), "pageview", "/a", at(2, 0))
	ev(hexKey("s2"), "signup", "/a", at(2, 1)) // a custom event is not a pageview
	ev(hexKey("s3"), "pageview", "/b", day)    // AT the day's start: counts
	ev(hexKey("s4"), "pageview", "/c", end)    // AT the day's end: the next day
	ev(hexKey("s5"), "pageview", "/c", day.Add(-time.Minute))
	mustMarkExcluded(t, c, ev(hexKey("s6"), "pageview", "/d", at(3, 0)))
	mustMarkExcludedNull(t, c, ev(hexKey("s7"), "pageview", "/e", at(3, 0)))
	conv := ev(hexKey("s8"), "pageview", "/f", at(4, 0))
	mustMarkConvicted(t, c, siteID, hexKey("s8"), conv)
	chLoadSiteFixture(t, c, chRawConn(t), siteID)

	norm := func(rows []database.PageDailyRow) []database.PageDailyRow {
		sort.Slice(rows, func(i, j int) bool { return rows[i].Path < rows[j].Path })
		return rows
	}
	readStart := time.Now().UTC()
	pg, err := c.ComputePageDailyDay(ctx, siteID, day, end, readStart, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []database.PageDailyRow{{Path: "/a", Pageviews: 3, Visitors: 2}, {Path: "/b", Pageviews: 1, Visitors: 1}}
	if mustJSON(norm(pg)) != mustJSON(want) {
		t.Fatalf("Postgres = %+v, want %+v (hand-computed)", pg, want)
	}

	cc.StartAvailabilityProbe(25*time.Millisecond, 2*time.Second)
	for deadline := time.Now().Add(5 * time.Second); !cc.Available() && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if !cc.Available() {
		t.Fatal("setup: chdash.Client never became Available()")
	}
	database.SetPageDailyCHArm(cc.PageDailyCHArm(30*time.Second, 2*time.Second))
	database.SetCHReadModeResolver(chread.NewClient(chread.Config{Client: cc, Surfaces: map[string]config.CHReadMode{database.CHPageDailySurface: config.CHReadOn}}))
	t.Cleanup(func() { database.SetPageDailyCHArm(nil); database.SetCHReadModeResolver(nil) })

	okBefore := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(database.CHPageDailySurface, "clickhouse", "ok"))
	ch, err := c.ComputePageDailyDay(analytics.WithSurface(ctx, database.CHPageDailySurface), siteID, day, end, readStart, nil)
	if err != nil {
		t.Fatal(err)
	}
	if ok := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(database.CHPageDailySurface, "clickhouse", "ok")); ok != okBefore+1 {
		t.Fatalf("clickhouse ok %v → %v: the read was not served by ClickHouse", okBefore, ok)
	}
	if mustJSON(norm(ch)) != mustJSON(norm(pg)) {
		t.Fatalf("ClickHouse %+v, Postgres %+v", ch, pg)
	}

	// A day with no countable traffic: no rows on either engine (the writer then prunes every path).
	empty, err := c.ComputePageDailyDay(analytics.WithSurface(ctx, database.CHPageDailySurface), siteID, day.AddDate(0, 0, -5), day.AddDate(0, 0, -4), readStart, nil)
	if err != nil || len(empty) != 0 {
		t.Fatalf("empty day: %+v %v", empty, err)
	}
}
