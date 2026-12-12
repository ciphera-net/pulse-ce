package database_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// TestVisitorCountSortsRouteThroughClickHouse: with the visitors surface on, the roster's
// count-sorted pages (pageviews, events, visits, and the two recency combinations without a
// decidable walk) are one per-day-state statement — the closed days from ds_visit, today raw
// (database.VisitorRawAggCHSQL), merged, sorted, tie-broken and paged on ClickHouse. Every sort,
// both orders, today alone and three days, page 1 and page 2, must equal the untagged Postgres
// statement row for row, and must be served by ClickHouse.
func TestVisitorCountSortsRouteThroughClickHouse(t *testing.T) {
	chAddr(t) // ClickHouse-backed: skip before seeding Postgres when it is absent
	c, siteID := rrSetup(t)
	ctx := context.Background()
	ev := func(session, visitor, name string, ts time.Time) string {
		return rrSeedEvent(t, c, siteID, rrEvent{sessionID: session, visitorID: visitor, eventName: name, path: "/", ts: ts})
	}
	d2, d1, today := rrDayStart(2), rrDayStart(1), rrDayStart(0)
	at := func(d time.Time, h int) time.Time { return d.Add(time.Duration(h) * time.Hour) }
	base := rrTodayTS(5 * time.Hour)
	off := func(m int) time.Time { return base.Add(time.Duration(m) * time.Minute) }

	// k1: closed days and today; today two visits (a 31-minute gap), 3 pageviews, 1 custom event.
	ev(hexKey("s1"), hexKey("k1"), "pageview", at(d2, 9))
	ev(hexKey("s2"), hexKey("k1"), "pageview", at(d1, 10))
	ev(hexKey("s3"), hexKey("k1"), "pageview", off(0))
	ev(hexKey("s3"), hexKey("k1"), "pageview", off(10))
	ev(hexKey("s3"), hexKey("k1"), "signup", off(41))
	ev(hexKey("s3"), hexKey("k1"), "pageview", off(42))
	// k2: today only; a custom event then a pageview EXACTLY 1800 s later: one visit.
	ev(hexKey("s4"), hexKey("k2"), "download", off(120))
	ev(hexKey("s4"), hexKey("k2"), "pageview", off(150))
	// k3 and k4: identical counts today (ties on every count sort): vkey ASC decides.
	ev(hexKey("s5"), hexKey("k3"), "pageview", off(60))
	ev(hexKey("s6"), hexKey("k4"), "pageview", off(61))
	// Two visitor ids in one session: the identity is the smaller (0e5 < e5).
	ev(hexKey("s7"), hexKey("e5"), "pageview", off(70))
	ev(hexKey("s7"), hexKey("0e5"), "pageview", off(71))
	ev(hexKey("s7"), hexKey("0e5"), "pageview", off(72))
	// No visitor id: the session is the identity.
	ev(hexKey("s8"), "", "pageview", off(80))
	// k6: closed day only.
	ev(hexKey("s9"), hexKey("k6"), "pageview", at(d1, 15))
	ev(hexKey("s9"), hexKey("k6"), "pageview", at(d1, 16))
	// Excluded and convicted rows never count.
	mustMarkExcluded(t, c, ev(hexKey("s3"), hexKey("k1"), "pageview", off(43)))
	conv := ev(hexKey("sa"), hexKey("k7"), "pageview", off(90))
	mustMarkConvicted(t, c, siteID, hexKey("sa"), conv)
	vsLoadAndBuild(t, c, siteID, rrTZ, rrLoc, []time.Time{d2, d1})

	type query struct {
		sort, order string
		start       time.Time
		page        int
	}
	var queries []query
	for _, sort := range []string{"pageviews", "events", "visits", "first_seen", "last_seen"} {
		for _, order := range []string{"desc", "asc"} {
			if (sort == "last_seen" && order == "desc") || (sort == "first_seen" && order == "asc") {
				continue // the recency walk, routed and tested separately
			}
			for _, start := range []time.Time{today, d2} {
				for _, page := range []int{1, 2} {
					queries = append(queries, query{sort, order, start, page})
				}
			}
		}
	}
	read := func(ctx context.Context, q query) ([]database.VisitorListRow, int) {
		t.Helper()
		rows, total, err := c.ListVisitors(ctx, database.VisitorListParams{SiteID: siteID, Timezone: rrTZ,
			Start: q.start, End: rrLiveEnd(today), Sort: q.sort, Order: q.order, Page: q.page, PageSize: 3})
		if err != nil {
			t.Fatalf("%+v: %v", q, err)
		}
		return rows, total
	}
	label := func(q query) string {
		days := "today"
		if q.start.Equal(d2) {
			days = "three days"
		}
		return fmt.Sprintf("%s %s, %s, page %d", q.sort, q.order, days, q.page)
	}

	pgRows := map[string][]database.VisitorListRow{}
	pgTotal := map[string]int{}
	for _, q := range queries {
		pgRows[label(q)], pgTotal[label(q)] = read(ctx, q)
	}
	// Sanity on the oracle, so two equally wrong engines cannot pass. The three-day numbers take k1
	// (d2, d1 and today) as one row: true only while those days share a month (vsOneMonth). The
	// engine comparison below runs every day.
	if top := pgRows["pageviews desc, three days, page 1"]; vsOneMonth(t, d2) && (len(top) != 3 || top[0].VisitorKey != hexKey("k1") ||
		top[0].Pageviews != 5 || top[0].Events != 1 || top[0].Visits != 4) {
		t.Fatalf("pageviews desc, three days: %s; want k1 first with 5 pageviews, 1 event, 4 visits", fmtRows(top))
	}
	if top := pgRows["visits desc, today, page 1"]; len(top) != 3 || top[0].VisitorKey != hexKey("k1") || top[0].Visits != 2 {
		t.Fatalf("visits desc, today: %s; want k1 first with 2 visits today (a 31-minute gap splits)", fmtRows(top))
	}
	if total := pgTotal["pageviews desc, today, page 1"]; total != 6 {
		t.Fatalf("today total %d, want 6 identities (k1, k2, k3, k4, 0e5, s8)", total)
	}

	vsStateClient(t)
	tagged := analytics.WithSurface(ctx, database.CHVisitorsSurface)

	for _, q := range queries {
		okBefore := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(database.CHVisitorsSurface, "clickhouse", "ok"))
		errBefore := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(database.CHVisitorsSurface, "clickhouse", "error"))
		rows, total := read(tagged, q)
		okAfter := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(database.CHVisitorsSurface, "clickhouse", "ok"))
		errAfter := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(database.CHVisitorsSurface, "clickhouse", "error"))
		if okAfter != okBefore+1 || errAfter != errBefore {
			t.Errorf("%s: %v ClickHouse-served and %v failed reads, want 1 and none", label(q), okAfter-okBefore, errAfter-errBefore)
		}
		if total != pgTotal[label(q)] || mustJSON(rows) != mustJSON(pgRows[label(q)]) {
			t.Errorf("%s:\n  postgres:   %d %s\n  clickhouse: %d %s", label(q), pgTotal[label(q)], fmtRows(pgRows[label(q)]), total, fmtRows(rows))
		}
	}
}
