package database_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// PULSE-306: the visitor explorer's raw statements on ClickHouse — the identities of a range (the
// raw part of per-day state's exact total, database.VisitorRawSessionKeysCHSQL) and one recency walk
// segment (database.VisitorLiveRecencyCHSQL) — must return exactly what the Postgres statements
// return (countDistinctVisitorsPG, rawRangeSegment): the same number of distinct (vkey, vmonth), and
// the same ordered recency candidates at every limit. Statement by statement, with hard cases the
// whole-read suites (chread_visitors_state_test.go) do not isolate: a session with two visitor ids,
// both range bounds inclusive, a session in two raw ranges, a site-local month edge.

// hexKey is a 32-character lowercase hex identity, the only shape the tracker mints.
func hexKey(prefix string) string { return prefix + strings.Repeat("0", 32-len(prefix)) }

func visitorsFixture(t *testing.T, c *database.Client, siteID string) (a, b, edge database.VisitorLiveRange) {
	t.Helper()
	// Three days back, but never the 1st: the month-edge session below sits at
	// 00:30 on the 1st, so on the 4th of any month a d on the 1st put it inside
	// range A, and both reads counted one identity too many (04-11-2026).
	d := rrDayStart(3)
	if d.Day() == 1 {
		d = rrDayStart(4)
	}
	at := func(h, m int) time.Time { return d.Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute) }
	ev := func(session, visitor, name string, ts time.Time) string {
		return rrSeedEvent(t, c, siteID, rrEvent{sessionID: session, visitorID: visitor, eventName: name, path: "/", ts: ts})
	}
	a = database.VisitorLiveRange{From: d, To: at(12, 0)}
	b = database.VisitorLiveRange{From: at(20, 0), To: rrLiveEnd(d)}

	ev(hexKey("a1"), hexKey("f1"), "pageview", at(1, 0))
	ev(hexKey("a1"), hexKey("f1"), "signup", at(2, 0)) // a custom event counts as activity
	// Two visitor ids in one session: the identity is the smaller.
	ev(hexKey("a2"), hexKey("e2"), "pageview", at(3, 0))
	ev(hexKey("a2"), hexKey("0e2"), "pageview", at(3, 5))
	// No visitor id: the session is the identity.
	ev(hexKey("a3"), "", "pageview", at(4, 0))
	// One session in both ranges: one identity, its first event in A.
	ev(hexKey("a4"), hexKey("f4"), "pageview", at(11, 0))
	ev(hexKey("a4"), hexKey("f4"), "pageview", at(21, 0))
	// Between the ranges: not live.
	ev(hexKey("a5"), hexKey("f5"), "pageview", at(15, 0))
	// The ranges' own bounds are inclusive.
	ev(hexKey("a6"), hexKey("f6"), "pageview", a.To)
	ev(hexKey("a7"), hexKey("f7"), "pageview", b.From)
	// Excluded and convicted events are never activity.
	mustMarkExcluded(t, c, ev(hexKey("a8"), hexKey("f8"), "pageview", at(5, 0)))
	conv := ev(hexKey("a9"), hexKey("f9"), "pageview", at(6, 0))
	mustMarkConvicted(t, c, siteID, hexKey("a9"), conv)
	// Equal last-seen for two identities: vkey ASC breaks the tie.
	ev(hexKey("b1"), hexKey("d1"), "pageview", at(9, 30))
	ev(hexKey("b2"), hexKey("c1"), "pageview", at(9, 30))
	// Equal first-seen too.
	ev(hexKey("b3"), hexKey("d3"), "pageview", at(0, 30))
	ev(hexKey("b4"), hexKey("c3"), "pageview", at(0, 30))

	// A session that starts 00:30 site-local on the 1st of this month is in THIS month in the
	// site's timezone and in the previous month in UTC.
	now := time.Now().In(rrLoc)
	first := time.Date(now.Year(), now.Month(), 1, 0, 30, 0, 0, rrLoc)
	ev(hexKey("c1"), hexKey("ab"), "pageview", first)
	edge = database.VisitorLiveRange{From: first.Add(-2 * time.Hour), To: first.Add(2 * time.Hour)}

	chLoadSiteFixture(t, c, chRawConn(t), siteID)
	return a, b, edge
}

func TestCHVisitorRawStatementsEquivalence(t *testing.T) {
	c, siteID := rrSetup(t)
	cc := chClient(t)
	ctx := context.Background()
	a, b, edge := visitorsFixture(t, c, siteID)
	tz := rrTZ
	// The state arms read the day-state tables unqualified, as in production (database pulse); a
	// plan with no served day still names them, so the schema must exist.
	if err := daystate.ApplySchema(ctx, chRawConnIn(t, "pulse")); err != nil {
		t.Fatalf("daystate.ApplySchema: %v", err)
	}
	arms := chClientIn(t, "pulse").VisitorStateArms(30*time.Second, 2*time.Second)
	chTotal := func(raw ...database.VisitorLiveRange) int {
		t.Helper()
		n, err := arms.Total(database.WithReadSnapshot(ctx, time.Now()), siteID, tz, database.VisitorStatePlan{Raw: raw})
		if err != nil {
			t.Fatalf("ClickHouse total over %v: %v", raw, err)
		}
		return n
	}

	for _, tc := range []struct {
		label string
		r     database.VisitorLiveRange
		want  int
	}{
		{"range A", a, 9},
		{"month edge", edge, 1},
	} {
		pg, err := database.CountDistinctVisitorsPGForTest(c, ctx, siteID, tc.r, tz)
		if err != nil {
			t.Fatalf("%s: Postgres: %v", tc.label, err)
		}
		if pg != tc.want {
			t.Errorf("%s: Postgres has %d identities, want %d", tc.label, pg, tc.want)
		}
		if ch := chTotal(tc.r); ch != pg {
			t.Errorf("%s: postgres %d identities, clickhouse %d", tc.label, pg, ch)
		}
	}
	// Two raw ranges in one statement (a floor-clamped first day and today, or an unservable closed
	// day): a4's session spans both and is ONE identity. Postgres has no two-range statement any
	// more, so the expectation is the fixture's own count: A's nine plus B's a7.
	if ch := chTotal(a, b); ch != 10 {
		t.Errorf("both ranges: clickhouse %d identities, want 10", ch)
	}

	// The count-sorted page over the raw part (database.VisitorRawAggCHSQL) row for row, months
	// included: the site's month, so 00:30 on the 1st in Brussels is this month, not UTC's previous.
	for _, r := range []struct {
		label string
		r     database.VisitorLiveRange
	}{{"range A", a}, {"month edge", edge}} {
		for _, sc := range [][2]string{{"pageviews", "DESC"}, {"visits", "ASC"}} {
			label := fmt.Sprintf("%s %s %s", r.label, sc[0], sc[1])
			pgRows, _, err := c.ListVisitors(ctx, database.VisitorListParams{SiteID: siteID, Timezone: tz,
				Start: r.r.From, End: r.r.To, Sort: sc[0], Order: sc[1], Page: 1, PageSize: 100})
			if err != nil {
				t.Fatalf("%s: Postgres: %v", label, err)
			}
			chRows, err := arms.Page(database.WithReadSnapshot(ctx, time.Now()), siteID, tz,
				database.VisitorStatePlan{Raw: []database.VisitorLiveRange{r.r}}, sc[0], sc[1], 100, 0)
			if err != nil {
				t.Fatalf("%s: ClickHouse: %v", label, err)
			}
			if mustJSON(chRows) != mustJSON(pgRows) {
				t.Errorf("%s:\n  postgres:   %s\n  clickhouse: %s", label, fmtRows(pgRows), fmtRows(chRows))
			}
		}
	}
	if rows, _, _ := c.ListVisitors(ctx, database.VisitorListParams{SiteID: siteID, Timezone: tz, Start: edge.From, End: edge.To,
		Sort: "pageviews", Order: "desc", Page: 1, PageSize: 10}); len(rows) != 1 || rows[0].Month != time.Now().In(rrLoc).Format("2006-01") {
		t.Errorf("month edge: %s, want one identity in %s", fmtRows(rows), time.Now().In(rrLoc).Format("2006-01"))
	}

	// The recency walk's segment, every limit, both directions, both ranges.
	for _, r := range []struct {
		label string
		r     database.VisitorLiveRange
	}{{"range A", a}, {"range B", b}} {
		for _, desc := range []bool{true, false} {
			for _, limit := range []int{1, 2, 3, 100} {
				label := fmt.Sprintf("%s desc=%v limit=%d", r.label, desc, limit)
				pg, err := database.RawRecencyPGForTest(c, ctx, siteID, r.r, desc, limit)
				if err != nil {
					t.Fatalf("%s: Postgres: %v", label, err)
				}
				ch, err := cc.VisitorLiveRecencyCH(ctx, siteID, r.r, desc, limit, time.Now(), 2*time.Second)
				if err != nil {
					t.Fatalf("%s: ClickHouse: %v", label, err)
				}
				if len(pg) != len(ch) {
					t.Fatalf("%s: postgres %v, clickhouse %v", label, pg, ch)
				}
				for i := range pg {
					if pg[i].Key != ch[i].Key || !pg[i].Extremum.Equal(ch[i].Extremum) {
						t.Errorf("%s row %d: postgres %s %s, clickhouse %s %s", label, i,
							pg[i].Key, pg[i].Extremum.UTC(), ch[i].Key, ch[i].Extremum.UTC())
					}
				}
			}
		}
	}
	// Two visitor ids in one session: the smaller is the identity (Postgres; ClickHouse equal above).
	pg, _ := database.RawRecencyPGForTest(c, ctx, siteID, a, true, 100)
	var keys []string
	for _, k := range pg {
		keys = append(keys, k.Key)
	}
	if got := strings.Join(keys, ","); !strings.Contains(got, hexKey("0e2")) || strings.Contains(got, hexKey("e2")+",") || strings.HasSuffix(got, hexKey("e2")) {
		t.Errorf("two-visitor session: %v", keys)
	}
}

// TestVisitorListRoutesThroughClickHouse drives ListVisitors itself for today with the visitors
// surface on: the whole read — total and recency walk over the raw part, no state built — is one
// ClickHouse-served read (counted), and the page and total equal the untagged Postgres answer.
func TestVisitorListRoutesThroughClickHouse(t *testing.T) {
	chAddr(t) // ClickHouse-backed: skip before seeding Postgres when it is absent
	c, siteID := rrSetup(t)
	ctx := context.Background()
	for i, ago := range []time.Duration{5 * time.Hour, 4 * time.Hour, 3 * time.Hour, 2 * time.Hour, time.Hour, 30 * time.Minute} {
		rrSeedEvent(t, c, siteID, rrEvent{sessionID: hexKey(fmt.Sprintf("d%d", i)), visitorID: hexKey(fmt.Sprintf("e%d", i%4)), path: "/", ts: rrTodayTS(ago)})
	}
	chLoadSiteFixture(t, c, chRawConn(t), siteID)
	p := database.VisitorListParams{SiteID: siteID, Timezone: rrTZ, Start: rrDayStart(0), End: rrLiveEnd(rrDayStart(0)),
		Sort: "last_seen", Order: "desc", Page: 1, PageSize: 3}

	pgRows, pgTotal, err := c.ListVisitors(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	if pgTotal != 4 || len(pgRows) != 3 {
		t.Fatalf("Postgres: total %d, %d rows; want 4 identities, a page of 3", pgTotal, len(pgRows))
	}

	vsStateClient(t)

	before := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(database.CHVisitorsSurface, "clickhouse", "ok"))
	chRows, chTotal, err := c.ListVisitors(analytics.WithSurface(ctx, database.CHVisitorsSurface), p)
	if err != nil {
		t.Fatal(err)
	}
	if after := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(database.CHVisitorsSurface, "clickhouse", "ok")); after != before+1 {
		t.Fatalf("visitors clickhouse ok %v → %v: the roster was not served by ClickHouse", before, after)
	}
	if chTotal != pgTotal || mustJSON(chRows) != mustJSON(pgRows) { // the wire form: see TestVisitorKeyedReadsRouteThroughClickHouse
		t.Fatalf("ClickHouse-routed list differs:\n  postgres:   %d %+v\n  clickhouse: %d %+v", pgTotal, pgRows, chTotal, chRows)
	}
}
