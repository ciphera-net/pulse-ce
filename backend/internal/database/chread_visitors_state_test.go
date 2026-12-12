package database_test

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
	"github.com/ciphera/pulse-backend/internal/cdc/precut"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// ══════════════════════════════════════════════════════════════════════════════════════════════
// The Visitors surface on per-day state (visitors_state.go, routed under CH_READ_VISITORS) against
// the Postgres implementation as the oracle. an internal note
// ══════════════════════════════════════════════════════════════════════════════════════════════
//
// Every test here follows one shape: seed Postgres events; copy them to ClickHouse and build
// per-day state through the real builder (daystate.BuildChunk); read EVERY query on the untagged
// ctx — Postgres alone, over raw events — as the oracle; then DELETE the site's events from
// Postgres and read every query again on the visitors surface. A state read that touched Postgres
// anywhere would now see an empty site and disagree; equal answers prove ClickHouse alone answered.
//
// 🔑 THE ORACLE (decided at the retirement of visit_rollup, 09/10-10-2026; the plan doc's §9). Until
// then the oracle was the legacy path: visit_rollup and the presence tables, written by the real
// visits rollup writer, for closed days, plus raw events for the rest. With those tables gone the
// oracle is the Postgres path that remains — visitors.go's *PG leaves over raw events, every day of
// the range — rather than a frozen test-only copy of the rollup writer: it is production code
// (CH_READ_VISITORS off, staging, an ineligible site), an independent implementation (Postgres SQL
// and the VisitNumberExpr kit against ClickHouse statements and stored state), and it answers every
// fixture here exactly — except ONE documented shape, a session whose visits carry different visitor
// ids on a closed day, which state keys per visit and Postgres per session. That shape is kept out
// of the shared fixtures and pinned on both sides by TestVisitorStateKeysAClosedDayPerVisit.

// vsStateClient wires the state arms against the test ClickHouse (database `pulse`, the restricted
// pulse_dashboard user) with CH_READ_VISITORS on.
func vsStateClient(t *testing.T) *chdash.Client {
	t.Helper()
	cc := chClientIn(t, "pulse")
	cc.StartAvailabilityProbe(25*time.Millisecond, 2*time.Second)
	for deadline := time.Now().Add(5 * time.Second); !cc.Available() && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if !cc.Available() {
		t.Fatal("setup: chdash.Client never became Available()")
	}
	database.SetVisitorStateArms(cc.VisitorStateArms(30*time.Second, 2*time.Second))
	database.SetCHReadModeResolver(chread.NewClient(chread.Config{Client: cc,
		Surfaces: map[string]config.CHReadMode{database.CHVisitorsSurface: config.CHReadOn}}))
	t.Cleanup(func() { database.SetVisitorStateArms(nil); database.SetCHReadModeResolver(nil) })
	return cc
}

// vsLoadAndBuild copies the site's Postgres events to ClickHouse and builds per-day state for days
// (site-local midnights in loc) through the real builder: settled tier unless a day is still
// inside the settling horizon, so both physical tiers are read back.
func vsLoadAndBuild(t *testing.T, c *database.Client, siteID, tz string, loc *time.Location, days []time.Time) *sql.DB {
	t.Helper()
	ctx := context.Background()
	ch := chRawConnIn(t, "pulse")
	chLoadSiteFixture(t, c, ch, siteID)
	if err := daystate.ApplySchema(ctx, ch); err != nil {
		t.Fatalf("daystate.ApplySchema: %v", err)
	}
	vsBuild(t, ch, siteID, tz, loc, days)
	return ch
}

func vsBuild(t *testing.T, ch *sql.DB, siteID, tz string, loc *time.Location, days []time.Time) {
	t.Helper()
	ctx := context.Background()
	lsn, commitTime, err := precut.Watermark(ctx, ch)
	if err != nil {
		t.Fatalf("precut.Watermark: %v", err)
	}
	var settled, settling []time.Time
	for _, d := range days {
		if daystate.IsSettling(d, loc, time.Now()) {
			settling = append(settling, d)
		} else {
			settled = append(settled, d)
		}
	}
	b := daystate.NewBuilder(ch)
	for _, part := range []struct {
		days []time.Time
		tier daystate.Tier
	}{{settled, daystate.Settled}, {settling, daystate.Settling}} {
		if len(part.days) == 0 {
			continue
		}
		if _, err := b.BuildChunk(ctx, daystate.BuildChunkInput{SiteID: siteID, TZ: tz, Loc: loc, Days: part.days,
			Tier: part.tier, BuiltLSN: lsn, BuiltCommitTime: commitTime}); err != nil {
			t.Fatalf("BuildChunk(%s, %v): %v", part.tier, part.days, err)
		}
	}
}

// vsWipePostgres removes the site's Postgres events — the only Postgres rows a Visitors read can
// use — so a state read that still touches Postgres cannot match.
func vsWipePostgres(t *testing.T, c *database.Client, siteID string) {
	t.Helper()
	if _, err := c.DB().Exec(`DELETE FROM events WHERE site_id = $1`, siteID); err != nil {
		t.Fatalf("wipe events: %v", err)
	}
}

// vsQuery is one Visitors read: a roster page, or (Key set) a profile, a visit page and the
// attributes of every listed key.
type vsQuery struct {
	label      string
	start, end time.Time
	sort       string
	order      string
	page       int
	pageSize   int
	key        string
	keys       []string
}

// vsRead is everything one vsQuery returns, as JSON (the wire shape the handler serves). A call
// that runs out of its own budget (MediumQueryTimeout, 8 s for pin + total + walk + keyed visits)
// is retried once: on a loaded shared test host one statement can take seconds, and this suite
// proves equality, not latency (production latency: the plan doc's §2).
func vsRead(t *testing.T, ctx context.Context, c *database.Client, siteID, tz string, q vsQuery) (got string, retried bool) {
	t.Helper()
	got, err := vsReadOnce(ctx, c, siteID, tz, q)
	if err != nil && strings.Contains(err.Error(), context.DeadlineExceeded.Error()) {
		t.Logf("%s: %v — retrying once (loaded host)", q.label, err)
		retried = true
		got, err = vsReadOnce(ctx, c, siteID, tz, q)
	}
	if err != nil {
		t.Fatalf("%s: %v", q.label, err)
	}
	return got, retried
}

func vsReadOnce(ctx context.Context, c *database.Client, siteID, tz string, q vsQuery) (string, error) {
	switch {
	case q.key != "":
		p, err := c.GetVisitorProfile(ctx, siteID, tz, q.key, q.start, q.end)
		if err != nil {
			return "", fmt.Errorf("profile: %w", err)
		}
		v1, t1, err := c.ListVisitorVisits(ctx, siteID, tz, q.key, q.start, q.end, 1, 2)
		if err != nil {
			return "", fmt.Errorf("visits p1: %w", err)
		}
		v2, t2, err := c.ListVisitorVisits(ctx, siteID, tz, q.key, q.start, q.end, 2, 2)
		if err != nil {
			return "", fmt.Errorf("visits p2: %w", err)
		}
		return fmt.Sprintf("profile=%s visits1=%d:%s visits2=%d:%s", mustJSON(p), t1, mustJSON(v1), t2, mustJSON(v2)), nil
	case q.keys != nil:
		a, err := c.VisitorAttributes(ctx, siteID, tz, q.start, q.end, q.keys)
		if err != nil {
			return "", fmt.Errorf("attributes: %w", err)
		}
		return mustJSON(a), nil
	default:
		rows, total, err := c.ListVisitors(ctx, database.VisitorListParams{SiteID: siteID, Timezone: tz,
			Start: q.start, End: q.end, Sort: q.sort, Order: q.order, Page: q.page, PageSize: q.pageSize})
		if err != nil {
			return "", fmt.Errorf("list: %w", err)
		}
		return fmt.Sprintf("total=%d rows=%s", total, mustJSON(rows)), nil
	}
}

// vsRosterQueries is every sort, both orders, pages 1..pages, over one range.
func vsRosterQueries(name string, start, end time.Time, pageSize, pages int) []vsQuery {
	var out []vsQuery
	for _, sort := range []string{"last_seen", "first_seen", "pageviews", "events", "visits"} {
		for _, order := range []string{"desc", "asc"} {
			for page := 1; page <= pages; page++ {
				out = append(out, vsQuery{label: fmt.Sprintf("%s: %s %s page %d", name, sort, order, page),
					start: start, end: end, sort: sort, order: order, page: page, pageSize: pageSize})
			}
		}
	}
	return out
}

// vsKeyQueries is a profile + visit pages per key, and one attribute fetch for all of them.
func vsKeyQueries(name string, start, end time.Time, keys []string) []vsQuery {
	out := []vsQuery{{label: name + ": attributes", start: start, end: end, keys: keys}}
	for _, k := range keys {
		out = append(out, vsQuery{label: name + ": key " + k[:6], start: start, end: end, key: k})
	}
	return out
}

// vsCompare reads every query on the visitors surface and compares it with the oracle, asserting
// each public call was served by ClickHouse (pulse_analytics_read_total{visitors, clickhouse, ok})
// and none failed or read Postgres. Every answer must equal the oracle exactly: the Postgres
// statements break every tie the way the state path does (vmonth after vkey, the later month for a
// key seen in two, session then visit number between two visits of one key at one instant).
func vsCompare(t *testing.T, c *database.Client, siteID, tz string, queries []vsQuery, oracle map[string]string) {
	t.Helper()
	tagged := analytics.WithSurface(context.Background(), database.CHVisitorsSurface)
	ok := func() float64 {
		return testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(database.CHVisitorsSurface, "clickhouse", "ok"))
	}
	bad := func() float64 {
		return testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(database.CHVisitorsSurface, "clickhouse", "error"))
	}
	pg := func() float64 {
		return testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(database.CHVisitorsSurface, "postgres", "ok"))
	}
	for _, q := range queries {
		okBefore, badBefore, pgBefore := ok(), bad(), pg()
		got, retried := vsRead(t, tagged, c, siteID, tz, q)
		calls := 1.0
		if q.key != "" {
			calls = 3 // profile + two visit pages
		}
		if retried {
			// The timed-out attempt counted its own ClickHouse error; what must still hold is that
			// no attempt read Postgres.
			if pg() != pgBefore {
				t.Errorf("%s: %v Postgres reads on visitors; want 0", q.label, pg()-pgBefore)
			}
		} else if ok()-okBefore != calls || bad() != badBefore || pg() != pgBefore {
			t.Errorf("%s: %v ClickHouse-served, %v failed, %v Postgres reads on visitors; want %v, 0, 0",
				q.label, ok()-okBefore, bad()-badBefore, pg()-pgBefore, calls)
		}
		if want := oracle[q.label]; got != want {
			t.Errorf("%s:\n  postgres: %s\n  state:    %s", q.label, want, got)
		}
	}
}

// TestVisitorStateMatchesPostgres is the main equivalence: every sort in both orders, pages 1..5
// (page size 3, so ties and page boundaries cross), the exact total, and every key's profile,
// visits and attributes, over four ranges — closed days with today, closed days with a
// floor-clamped partial first day, one closed day, today alone — first with one closed day NOT
// built (read raw), then with every day built. Fixture hard cases: two visitors tied on last_seen
// to the microsecond, a custom event bridging a pageview gap (one visit), a gap over 30 minutes
// (two visits), visits with no visitor_id (the session is the identity), a pageview-less visit (no
// entry path), an excluded row and convicted sessions on a closed day and today. (A session whose
// visits carry different visitor ids is TestVisitorStateKeysAClosedDayPerVisit's.)
func TestVisitorStateMatchesPostgres(t *testing.T) {
	chAddr(t) // ClickHouse-backed: skip before seeding Postgres when it is absent
	c, siteID := rrSetup(t)
	tz := rrTZ
	d := func(n int) time.Time { return rrDayStart(n) }
	at := func(day time.Time, h, m int) time.Time {
		return day.Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute)
	}
	today := d(0)
	// Today's events sit inside [today, rrNow] whatever the hour this runs at — never in the
	// future, the trap rrTodayTS has after Brussels midnight (its anchor floors at 06:30 local).
	elapsed := rrNow.Sub(today)
	todayAt := func(frac float64) time.Time { return today.Add(time.Duration(float64(elapsed) * frac)) }
	type e struct {
		session, visitor, name, path, ref, country string
		ts                                         time.Time
	}
	seed := func(x e) string {
		if x.name == "" {
			x.name = "pageview"
		}
		return rrSeedEvent(t, c, siteID, rrEvent{sessionID: hexKey(x.session), visitorID: hexKeyOrEmpty(x.visitor),
			eventName: x.name, path: x.path, referrer: x.ref, country: x.country, browser: "Firefox", ts: x.ts,
			engagedDuration: rrF64(7)})
	}
	// V1: four days, the closed ones with two pageviews or an excluded row.
	seed(e{"b011", "a01", "", "/a", "https://one.example", "BE", at(d(5), 10, 0)})
	seed(e{"b011", "a01", "", "/b", "", "NL", at(d(5), 10, 5)})
	seed(e{"b012", "a01", "", "/c", "", "BE", at(d(3), 9, 0)})
	mustMarkExcluded(t, c, seed(e{"b012", "a01", "", "/x", "", "BE", at(d(3), 9, 2)}))
	seed(e{"b013", "a01", "", "/d", "", "DE", at(d(1), 20, 0)})
	seed(e{"b014", "a01", "", "/e", "", "FR", todayAt(0.6)})
	// V2 and V3: last_seen equal to the microsecond on d2.
	tie := at(d(2), 14, 0).Add(123456 * time.Microsecond)
	seed(e{"b021", "a02", "", "/f", "", "BE", at(d(4), 11, 0)})
	seed(e{"b022", "a02", "", "/g", "", "BE", tie})
	seed(e{"b031", "a03", "", "/h", "https://three.example", "US", at(d(2), 13, 0)})
	seed(e{"b031", "a03", "", "/i", "", "US", tie})
	// V4: a custom event bridges two 35-minute pageview gaps (one visit), then a 50-minute gap.
	seed(e{"b041", "a04", "", "/j", "", "BE", at(d(4), 8, 0)})
	seed(e{"b041", "a04", "signup", "/j", "", "BE", at(d(4), 8, 35)})
	seed(e{"b041", "a04", "", "/k", "", "BE", at(d(4), 9, 10)})
	seed(e{"b041", "a04", "", "/l", "", "NL", at(d(4), 10, 0)})
	// No visitor_id: the session is the identity (a closed day, and today).
	seed(e{"c05", "", "", "/m", "", "", at(d(3), 12, 0)})
	seed(e{"c06", "", "", "/n", "", "", todayAt(0.3)})
	// V5: a custom-event-only visit (no entry path), then a pageview on another day.
	seed(e{"b051", "a05", "download", "/q", "", "BE", at(d(4), 15, 0)})
	seed(e{"b052", "a05", "", "/r", "https://five.example", "BE", at(d(1), 11, 0)})
	// Convicted sessions on a closed day and today: never visible.
	mustMarkConvicted(t, c, siteID, hexKey("c08"), seed(e{"c08", "a08", "", "/s", "", "BE", at(d(2), 16, 0)}))
	mustMarkConvicted(t, c, siteID, hexKey("c09"), seed(e{"c09", "a09", "", "/t", "", "BE", todayAt(0.5)}))
	// Fillers: one pageview each, so pages fill.
	for i, day := range []time.Time{d(6), d(6), d(4), d(2), d(1)} {
		seed(e{fmt.Sprintf("d%02d", i), fmt.Sprintf("e%02d", i), "", "/u", "", "BE", at(day, 7+i, 0)})
	}
	seed(e{"d09", "e09", "", "/v", "", "BE", todayAt(0.8)})

	end := rrNow
	// Keys: multi-day, tied, bridged, pageview-less, a session key on a closed day and today, a
	// convicted visitor and one that never existed (nil profile on both engines).
	keys := []string{hexKey("a01"), hexKey("a02"), hexKey("a04"), hexKey("a05"), hexKey("c05"),
		hexKey("c06"), hexKey("a08"), hexKey("ff")}
	var queries []vsQuery
	queries = append(queries, vsRosterQueries("six days and today", d(6), end, 3, 5)...)
	queries = append(queries, vsRosterQueries("partial first day", at(d(4), 13, 30), rrLiveEnd(d(1)), 3, 2)...)
	queries = append(queries, vsRosterQueries("one closed day", d(2), rrLiveEnd(d(2)), 3, 2)...)
	queries = append(queries, vsRosterQueries("today", today, end, 3, 1)...)
	queries = append(queries, vsKeyQueries("six days and today", d(6), end, keys)...)
	queries = append(queries, vsKeyQueries("partial first day", at(d(4), 13, 30), rrLiveEnd(d(1)), keys)...)

	oracle := map[string]string{}
	for _, q := range queries {
		oracle[q.label], _ = vsRead(t, context.Background(), c, siteID, tz, q)
	}
	// The oracle itself, so two equally wrong engines cannot pass. The 13 count one row per key, true
	// only while the six days and today share a month (vsOneMonth).
	if got := oracle["six days and today: last_seen desc page 1"]; vsOneMonth(t, d(6)) && !containsAll(got, "total=13") {
		t.Fatalf("oracle total over six days and today: %s; want 13 identities (a01..a05, c05, c06, e00..e04, e09)", got)
	}
	if got := oracle["one closed day: last_seen desc page 1"]; !containsAll(got, hexKey("a02"), hexKey("a03"), "total=3") {
		t.Fatalf("oracle on the tie day: %s; want a02 and a03 tied first, 3 identities (a02, a03, e03)", got)
	}

	ch := vsLoadAndBuild(t, c, siteID, tz, rrLoc, []time.Time{d(6), d(5), d(4), d(2), d(1)}) // NOT d(3)
	vsStateClient(t)
	vsWipePostgres(t, c, siteID)

	t.Run("one closed day read raw", func(t *testing.T) {
		rawBefore := testutil.ToFloat64(metrics.VisitorStateClosedDays.WithLabelValues("raw"))
		vsCompare(t, c, siteID, tz, queries, oracle)
		if testutil.ToFloat64(metrics.VisitorStateClosedDays.WithLabelValues("raw")) == rawBefore {
			t.Error("no closed day was read raw: the unbuilt day must be")
		}
	})
	vsBuild(t, ch, siteID, tz, rrLoc, []time.Time{d(3)})
	t.Run("every closed day from state", func(t *testing.T) {
		vsCompare(t, c, siteID, tz, queries, oracle)
	})
}

// TestVisitorVisitTimeCountsPagesNotTheEventsBetween (ask 32, 03-12-2026,
// an internal note): a visit's time on the Visitors surface is its pages'
// time as PageTimeExpr defines it (one pageview to the next, the last page its own measurement), on every engine and
// every part of a range. The reported visit, to the millisecond: / read 14 s, a click on the way out, /pricing read
// 116 s with five clicks in its first 16 s. With next_ts over every event each page was cut at the next click and
// each click added its own gap: 30.49 s, the visit's span. The pages say 14 + 116 = 130 s. Seeded on a closed day and
// on today; read on Postgres (the oracle), then on ClickHouse with today raw and the closed day first raw, then built
// into state (ds_visit).
func TestVisitorVisitTimeCountsPagesNotTheEventsBetween(t *testing.T) {
	chAddr(t) // ClickHouse-backed: skip before seeding Postgres when it is absent
	c, siteID := rrSetup(t)
	tz := rrTZ
	closed := rrDayStart(2)
	today := rrDayStart(0)
	todayAt := func(frac float64) time.Time { return today.Add(time.Duration(float64(rrNow.Sub(today)) * frac)) }
	seedVisit := func(key string, t0 time.Time) {
		ms := func(n int) time.Time { return t0.Add(time.Duration(n) * time.Millisecond) }
		ev := func(name, path string, at int, engaged *float64) {
			rrSeedEvent(t, c, siteID, rrEvent{sessionID: key, visitorID: key, eventName: name, path: path, ts: ms(at),
				browser: "Chrome", os: "Windows", deviceType: "desktop", country: "PL", engagedDuration: engaged})
		}
		ev("pageview", "/", 0, rrF64(14))
		ev("pulse_click", "/", 14041, nil)
		ev("pageview", "/pricing", 14270, rrF64(116))
		for _, at := range []int{25739, 27210, 27628, 28015, 30522} {
			ev("pulse_click", "/pricing", at, nil)
		}
	}
	onClosed, onToday := hexKey("f01"), hexKey("f02")
	seedVisit(onClosed, closed.Add(20*time.Hour+59*time.Minute))
	seedVisit(onToday, todayAt(0.5))

	check := func(label string, ctx context.Context) {
		t.Helper()
		for _, key := range []string{onClosed, onToday} {
			visits, total, err := c.ListVisitorVisits(ctx, siteID, tz, key, closed, rrNow, 1, 5)
			if err != nil {
				t.Fatalf("%s: visits of %s: %v", label, key[:6], err)
			}
			if total != 1 || len(visits) != 1 || visits[0].Pageviews != 2 || visits[0].Events != 6 {
				t.Fatalf("%s: visits of %s: total %d, %s; want one visit of 2 pages and 6 clicks", label, key[:6], total, mustJSON(visits))
			}
			if d := visits[0].DurationSeconds; d == nil || *d != 130 {
				t.Errorf("%s: visit time of %s = %s; want 130 s (14 + 116), never the 30.49 s span", label, key[:6], mustJSON(d))
			}
			p, err := c.GetVisitorProfile(ctx, siteID, tz, key, closed, rrNow)
			if err != nil || p == nil {
				t.Fatalf("%s: profile of %s: %+v, %v", label, key[:6], p, err)
			}
			if p.AvgVisitSeconds == nil || *p.AvgVisitSeconds != 130 {
				t.Errorf("%s: average visit time of %s = %s; want 130 s", label, key[:6], mustJSON(p.AvgVisitSeconds))
			}
		}
	}
	check("postgres", context.Background())

	tagged := analytics.WithSurface(context.Background(), database.CHVisitorsSurface)
	ch := chRawConnIn(t, "pulse")
	chLoadSiteFixture(t, c, ch, siteID)
	if err := daystate.ApplySchema(context.Background(), ch); err != nil {
		t.Fatalf("daystate.ApplySchema: %v", err)
	}
	vsStateClient(t)
	vsWipePostgres(t, c, siteID)
	check("clickhouse, every day raw", tagged)
	vsBuild(t, ch, siteID, tz, rrLoc, []time.Time{closed})
	check("clickhouse, the closed day from state", tagged)
}

func hexKeyOrEmpty(prefix string) string {
	if prefix == "" {
		return ""
	}
	return hexKey(prefix)
}

func containsAll(s string, subs ...string) bool {
	for _, sub := range subs {
		if !strings.Contains(s, sub) {
			return false
		}
	}
	return true
}

// vsMonthOffset is create_monthly_partition's argument for a calendar month, relative to now.
func vsMonthOffset(y int, m time.Month) int {
	now := time.Now().UTC()
	return (y-now.Year())*12 + int(m-now.Month())
}

// vsOneMonth reports whether every day from earliest through today lies in one site-local calendar
// month. A visitor_id key seen on both sides of the 1st has one row per identity-month
// (TestVisitorStateMonthBoundaryAndDST pins that with fixed dates), so a fixture that spreads one
// key over the last few days and hand-counts one row per key holds only while those days share a
// month: on the 1st and 2nd for a window from rrDayStart(2), up to the 6th for one from
// rrDayStart(6). Such checks run only when this is true and log when they do not; the
// engine-against-Postgres comparisons around them run every day.
func vsOneMonth(t *testing.T, earliest time.Time) bool {
	t.Helper()
	a, b := earliest.In(rrLoc), rrDayStart(0)
	if a.Year() == b.Year() && a.Month() == b.Month() {
		return true
	}
	t.Logf("%s and today (%s) are in different calendar months in %s: the single-month oracle counts are not checked today",
		a.Format("2006-01-02"), b.Format("2006-01-02"), rrTZ)
	return false
}

// TestVisitorStateMonthBoundaryAndDST: closed historical ranges on both sides of a site-local
// month boundary and across both DST transitions (Brussels, spring-forward 29-03-2026 and
// fall-back 25-10-2025). A site whose identity window is 30 days keeps one visitor_id across the
// month boundary, so one vkey has two identity-months: the total and the count-sorted pages count
// it twice, as Postgres does (its two rows tie on the events sort, so vmonth orders them, on both
// engines); the recency pages list it once (the walk is per key) with ONE month's
// row, the later month's on both engines (aggregateVisitorsByKeysPG's ORDER BY, visitorAggAcc.byKey),
// which this test asserts for that key. An event at 00:30 local on the 1st (22:30 UTC the day
// before) belongs to the new month. On the DST days a session's two pageviews 60 REAL minutes
// apart (two wall-clock hours on spring-forward, the same wall-clock hour twice on fall-back) are
// two visits on both engines.
func TestVisitorStateMonthBoundaryAndDST(t *testing.T) {
	chAddr(t) // ClickHouse-backed: skip before seeding Postgres when it is absent
	c, siteID := rrSetupIn(t, rrDefaultTZ)
	tz := rrTZ
	for _, ym := range [][2]int{{2026, 3}, {2026, 4}, {2025, 10}} {
		if _, err := c.DB().Exec(`SELECT create_monthly_partition($1)`, vsMonthOffset(ym[0], time.Month(ym[1]))); err != nil {
			t.Fatalf("create partition %v: %v", ym, err)
		}
	}
	seed := func(session, visitor, path string, ts time.Time) {
		rrSeedEvent(t, c, siteID, rrEvent{sessionID: hexKey(session), visitorID: hexKeyOrEmpty(visitor), path: path,
			country: "BE", browser: "Firefox", ts: ts, engagedDuration: rrF64(5)})
	}
	b := func(y int, m time.Month, d, h, min int) time.Time { return time.Date(y, m, d, h, min, 0, 0, rrLoc) }
	// The cross-month identity: one visitor_id on 30-03, 31-03 and 01-04 (different sessions).
	seed("b101", "a10", "/a", b(2026, 3, 30, 10, 0))
	seed("b102", "a10", "/b", b(2026, 3, 31, 18, 0))
	seed("b102", "a10", "/b2", b(2026, 3, 31, 18, 5))
	seed("b103", "a10", "/c", b(2026, 4, 1, 9, 0))
	// The key's two rows tie on the events sort (0 and 0): vmonth decides, on both engines.
	// 00:30 on 01-04 in Brussels is 22:30 UTC on 31-03: April, not March.
	seed("b111", "a11", "/d", b(2026, 4, 1, 0, 30))
	// Spring-forward (29-03-2026, 02:00 CET -> 03:00 CEST): 01:30 CET and 03:30 CEST are 60 real
	// minutes apart, two wall-clock hours: two visits.
	seed("b121", "a12", "/e", b(2026, 3, 29, 1, 30))
	seed("b121", "a12", "/f", time.Date(2026, 3, 29, 1, 30, 0, 0, time.UTC)) // 03:30 CEST
	seed("b131", "a13", "/g", b(2026, 3, 28, 23, 50))
	// Fall-back (25-10-2025, 03:00 CEST -> 02:00 CET): 02:30 CEST then 02:30 CET, 60 real minutes
	// apart, the same wall-clock time twice: two visits.
	seed("b141", "a14", "/h", time.Date(2025, 10, 25, 0, 30, 0, 0, time.UTC))
	seed("b141", "a14", "/i", time.Date(2025, 10, 25, 1, 30, 0, 0, time.UTC))
	seed("b151", "", "/j", time.Date(2025, 10, 25, 23, 30, 0, 0, time.UTC)) // 00:30 CET on the 26th

	var springDays, fallDays []time.Time
	for day := b(2026, 3, 27, 0, 0); day.Before(b(2026, 4, 3, 0, 0)); day = day.AddDate(0, 0, 1) {
		springDays = append(springDays, day)
	}
	for day := b(2025, 10, 24, 0, 0); day.Before(b(2025, 10, 28, 0, 0)); day = day.AddDate(0, 0, 1) {
		fallDays = append(fallDays, day)
	}

	keys := []string{hexKey("a10"), hexKey("a11"), hexKey("a12"), hexKey("a13"), hexKey("a14"), hexKey("b151")}
	var queries []vsQuery
	queries = append(queries, vsRosterQueries("spring", springDays[0], rrLiveEnd(springDays[len(springDays)-1]), 2, 3)...)
	queries = append(queries, vsRosterQueries("march only", springDays[0], rrLiveEnd(b(2026, 3, 31, 0, 0)), 2, 2)...)
	queries = append(queries, vsRosterQueries("fall", fallDays[0], rrLiveEnd(fallDays[len(fallDays)-1]), 2, 2)...)
	queries = append(queries, vsKeyQueries("spring", springDays[0], rrLiveEnd(springDays[len(springDays)-1]), keys)...)
	queries = append(queries, vsKeyQueries("fall", fallDays[0], rrLiveEnd(fallDays[len(fallDays)-1]), keys)...)
	oracle := map[string]string{}
	for _, q := range queries {
		oracle[q.label], _ = vsRead(t, context.Background(), c, siteID, tz, q)
	}
	spring := oracle["spring: pageviews desc page 1"] + oracle["spring: pageviews desc page 2"] + oracle["spring: pageviews desc page 3"]
	if !containsAll(spring, "total=5", `{"visitor_key":"`+hexKey("a10")+`","month":"2026-03"`,
		`{"visitor_key":"`+hexKey("a10")+`","month":"2026-04"`, `{"visitor_key":"`+hexKey("a11")+`","month":"2026-04"`) {
		t.Fatalf("oracle spring pages: %s; want 5 identities — a10 in March and April, a11 in April, a12, a13", spring)
	}
	if got := oracle["fall: visits desc page 1"]; !containsAll(got, `"visits":2`) {
		t.Fatalf("oracle fall-back visits: %s; want a14 with two visits", got)
	}

	vsLoadAndBuild(t, c, siteID, tz, rrLoc, append(append([]time.Time{}, springDays...), fallDays...))
	vsStateClient(t)
	vsWipePostgres(t, c, siteID)

	// The cross-month key's recency row is its later month on the oracle, so the exact comparison
	// below holds the state path to it too.
	for _, label := range []string{"spring: last_seen desc page 1", "spring: last_seen desc page 2", "spring: last_seen desc page 3"} {
		if got := oracle[label]; containsAll(got, hexKey("a10")) && !containsAll(got, `"visitor_key":"`+hexKey("a10")+`","month":"2026-04"`) {
			t.Fatalf("oracle %s: %s; want the cross-month key's later month (2026-04)", label, got)
		}
	}
	vsCompare(t, c, siteID, tz, queries, oracle)
}

// TestVisitorStateRebuildPinsTheNewGeneration: a conviction after a closed day was built. The
// rebuild writes a NEW generation beside the old one (ds_visit keeps both until the collector
// runs), so a read must pin ds_meta's current generation — reading every generation would count
// the day twice — and the raw part (today) must read pulse.events with FINAL, because the
// conviction arrives as a newer row version the test keeps unmerged (SYSTEM STOP MERGES).
func TestVisitorStateRebuildPinsTheNewGeneration(t *testing.T) {
	chAddr(t) // ClickHouse-backed: skip before seeding Postgres when it is absent
	c, siteID := rrSetup(t)
	tz := rrTZ
	d2, today := rrDayStart(2), rrDayStart(0)
	todayAt := func(frac float64) time.Time { return today.Add(time.Duration(float64(rrNow.Sub(today)) * frac)) }
	ev := func(session, visitor, path string, ts time.Time) string {
		return rrSeedEvent(t, c, siteID, rrEvent{sessionID: hexKey(session), visitorID: hexKey(visitor), path: path,
			country: "BE", browser: "Firefox", ts: ts, engagedDuration: rrF64(4)})
	}
	ev("b201", "a20", "/a", d2.Add(9*time.Hour))
	convictLater := ev("b202", "a21", "/b", d2.Add(10*time.Hour))
	ev("b203", "a22", "/c", d2.Add(11*time.Hour))
	ev("b204", "a20", "/d", todayAt(0.4))
	convictToday := ev("b205", "a23", "/e", todayAt(0.6))
	ch := vsLoadAndBuild(t, c, siteID, tz, rrLoc, []time.Time{d2})

	// Cerberus convicts one session on the built day and one today, after the build.
	mustMarkConvicted(t, c, siteID, hexKey("b202"), convictLater)
	mustMarkConvicted(t, c, siteID, hexKey("b205"), convictToday)
	chreadStopMerges(t, ch)
	chLoadSiteFixture(t, c, ch, siteID) // the conviction as newer, unmerged row versions
	vsBuild(t, ch, siteID, tz, rrLoc, []time.Time{d2})

	var gens uint64
	if err := ch.QueryRow(`SELECT uniqExact(generation) FROM (SELECT generation FROM ds_visit WHERE site_id = {s:UUID} UNION ALL SELECT generation FROM ds_visit_settling WHERE site_id = {s:UUID})`,
		chdriver.Named("s", siteID)).Scan(&gens); err != nil {
		t.Fatalf("count generations: %v", err)
	}
	if gens < 2 {
		t.Fatalf("ds_visit holds %d generation(s) for the site; the test needs the superseded one still present", gens)
	}

	queries := append(vsRosterQueries("two days", d2, rrNow, 10, 1),
		vsKeyQueries("two days", d2, rrNow, []string{hexKey("a20"), hexKey("a21"), hexKey("a22"), hexKey("a23")})...)
	oracle := map[string]string{}
	for _, q := range queries {
		oracle[q.label], _ = vsRead(t, context.Background(), c, siteID, tz, q)
	}
	// a20 spans d2 and today: one row only while they share a month (vsOneMonth).
	if got := oracle["two days: last_seen desc page 1"]; vsOneMonth(t, d2) && !containsAll(got, "total=2") {
		t.Fatalf("oracle after the convictions: %s; want 2 identities (a20, a22)", got)
	}
	vsStateClient(t)
	vsWipePostgres(t, c, siteID)
	vsCompare(t, c, siteID, tz, queries, oracle)
}

// TestVisitorStateDayBuiltWhileOpenIsReadRaw: the builder writes a day's visits only once it has
// closed (daystate.BuildChunk), so a generation built while its day was open carries none, and the
// read path must not serve it: VisitorStatePin refuses it (built_at before the day's end) and the
// day is read raw, matching Postgres. Today's own build writes no ds_visit rows at all.
func TestVisitorStateDayBuiltWhileOpenIsReadRaw(t *testing.T) {
	chAddr(t) // ClickHouse-backed: skip before seeding Postgres when it is absent
	c, siteID := rrSetup(t)
	tz := rrTZ
	d1, today := rrDayStart(1), rrDayStart(0)
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: hexKey("b301"), visitorID: hexKey("a30"), path: "/a", ts: d1.Add(8 * time.Hour)})
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: hexKey("b302"), visitorID: hexKey("a31"), path: "/b",
		ts: today.Add(rrNow.Sub(today) / 2)})
	ch := vsLoadAndBuild(t, c, siteID, tz, rrLoc, []time.Time{d1, today})

	var openRows uint64
	if err := ch.QueryRow(`SELECT count() FROM (SELECT 1 FROM ds_visit WHERE site_id = {s:UUID} AND day = toDate({d:String})
		UNION ALL SELECT 1 FROM ds_visit_settling WHERE site_id = {s:UUID} AND day = toDate({d:String}))`,
		chdriver.Named("s", siteID), chdriver.Named("d", today.Format("2006-01-02"))).Scan(&openRows); err != nil {
		t.Fatalf("count open-day visits: %v", err)
	}
	if openRows != 0 {
		t.Fatalf("today's build wrote %d ds_visit rows; an open day carries none", openRows)
	}

	// Simulate d1's current generation having been built at 23:59 on d1 (the last open build): a
	// newer ds_meta row whose built_at precedes the day's end.
	gen := uint64(time.Now().UnixMicro()) + 1_000_000
	if _, err := ch.Exec(`INSERT INTO ds_meta_settling (site_id, day, generation, built_lsn, built_commit_time, tz, def_hash,
			crossing_prev, crossing_next, row_count, built_at)
		VALUES ({s:UUID}, toDate({d:String}), {g:UInt64}, 1, now64(6), {tz:String}, {h:String}, 0, 0, 1, {b:DateTime64(6)})`,
		chdriver.Named("s", siteID), chdriver.Named("d", d1.Format("2006-01-02")), chdriver.Named("g", gen),
		chdriver.Named("tz", tz), chdriver.Named("h", daystate.DefHash()),
		chdriver.Named("b", d1.AddDate(0, 0, 1).Add(-time.Minute).UTC())); err != nil {
		t.Fatalf("insert open-built ds_meta: %v", err)
	}
	cc := vsStateClient(t)
	pins, err := cc.VisitorStatePin(context.Background(), siteID, tz, []time.Time{d1})
	if err != nil {
		t.Fatalf("VisitorStatePin: %v", err)
	}
	if len(pins) != 1 || pins[0].Servable || pins[0].Generation != gen {
		t.Fatalf("pin %+v; want generation %d, not servable (built before the day ended)", pins, gen)
	}

	queries := append(vsRosterQueries("yesterday and today", d1, rrNow, 10, 1),
		vsKeyQueries("yesterday and today", d1, rrNow, []string{hexKey("a30"), hexKey("a31")})...)
	oracle := map[string]string{}
	for _, q := range queries {
		oracle[q.label], _ = vsRead(t, context.Background(), c, siteID, tz, q)
	}
	vsWipePostgres(t, c, siteID)
	vsCompare(t, c, siteID, tz, queries, oracle)
}

// TestVisitorStateKeysAClosedDayPerVisit pins the ONE shape on which per-day state and the Postgres
// oracle disagree by design, on both sides, so neither can change silently. A session whose visits
// carry different visitor ids — its first visit with none and its second with one (c07), or two
// different ids (c10) — is ONE identity per session to every raw statement (COALESCE(MIN(visitor_id),
// session_id) over the session: visitors.go, VisitorRaw*CHSQL), but a closed day served from state
// names each visit by itself, because ds_visit is written with the retired visits rollup writer's
// per-visit key (database.VisitRollupDaySelectCH). So the day counts two identities while it is open
// or unbuilt (c07's under a07, c10's under a0f) and four once state serves it (c07, a07, a1f, a0f) —
// the legacy visit_rollup path behaved the same way. The keyed reads agree on both sides, for a
// reason of their own: they scope to rows carrying the key (session_id or visitor_id = key), so
// a07's profile sees only the visit stamped a07 either way. Measured on production 10-10-2026: 575
// of 399,699 sessions over two days carried two visitor ids (0.14 %), and no row since the identity
// epoch has none. Making the engines agree is a definition change to ds_visit (a DefHash move, every
// day rebuilt), out of scope for the retirement that found it — the plan doc's §9 records it.
func TestVisitorStateKeysAClosedDayPerVisit(t *testing.T) {
	chAddr(t) // ClickHouse-backed: skip before seeding Postgres when it is absent
	c, siteID := rrSetup(t)
	tz := rrTZ
	d2 := rrDayStart(2)
	at := func(h int) time.Time { return d2.Add(time.Duration(h) * time.Hour) }
	seed := func(session, visitor, path string, ts time.Time) {
		rrSeedEvent(t, c, siteID, rrEvent{sessionID: hexKey(session), visitorID: hexKeyOrEmpty(visitor), path: path,
			country: "BE", browser: "Firefox", ts: ts, engagedDuration: rrF64(5)})
	}
	// Two visits each (60 minutes apart, over the 30-minute gap).
	seed("c07", "", "/o", at(9))
	seed("c07", "a07", "/p", at(10))
	seed("c10", "a1f", "/q", at(12))
	seed("c10", "a0f", "/r", at(13))
	seed("c30", "a30", "/s", at(14)) // an ordinary visitor, for contrast

	q := database.VisitorListParams{SiteID: siteID, Timezone: tz, Start: d2, End: rrLiveEnd(d2),
		Sort: "last_seen", Order: "desc", Page: 1, PageSize: 10}
	read := func(ctx context.Context) (rows []database.VisitorListRow, total int, a07 *database.VisitorProfile) {
		t.Helper()
		rows, total, err := c.ListVisitors(ctx, q)
		if err != nil {
			t.Fatalf("ListVisitors: %v", err)
		}
		if a07, err = c.GetVisitorProfile(ctx, siteID, tz, hexKey("a07"), q.Start, q.End); err != nil {
			t.Fatalf("GetVisitorProfile: %v", err)
		}
		return rows, total, a07
	}
	keysOf := func(rows []database.VisitorListRow) string {
		var ks []string
		for _, r := range rows {
			ks = append(ks, fmt.Sprintf("%s:%d", strings.TrimRight(r.VisitorKey, "0"), r.Visits))
		}
		return strings.Join(ks, " ")
	}

	// Postgres, per session: c07's visits are a07's, c10's are a0f's (the smaller id) — three
	// identities. Each listed key's numbers come from the rows carrying it (one visit each).
	pgRows, pgTotal, pgA07 := read(context.Background())
	if got, want := keysOf(pgRows), "a3:1 a0f:1 a07:1"; pgTotal != 3 || got != want || pgA07 == nil || pgA07.Visits != 1 {
		t.Fatalf("Postgres: total %d, rows %s, a07 profile %+v; want 3 identities %q and a07 with 1 visit", pgTotal, got, pgA07, want)
	}

	ch := vsLoadAndBuild(t, c, siteID, tz, rrLoc, nil) // copied, nothing built yet
	vsStateClient(t)
	vsWipePostgres(t, c, siteID)
	tagged := analytics.WithSurface(context.Background(), database.CHVisitorsSurface)

	// Unbuilt, the closed day is read raw: per session, exactly the Postgres answer.
	rawRows, rawTotal, rawA07 := read(tagged)
	if rawTotal != pgTotal || mustJSON(rawRows) != mustJSON(pgRows) || profileWire(rawA07) != profileWire(pgA07) {
		t.Fatalf("state, day read raw: total %d rows %s a07 %s; want Postgres' %d %s %s",
			rawTotal, keysOf(rawRows), profileWire(rawA07), pgTotal, keysOf(pgRows), profileWire(pgA07))
	}

	// Built, the day is served from ds_visit: per visit, five identities of one visit each — c07 and
	// a1f appear as identities of their own.
	vsBuild(t, ch, siteID, tz, rrLoc, []time.Time{d2})
	stRows, stTotal, stA07 := read(tagged)
	if got, want := keysOf(stRows), "a3:1 a0f:1 a1f:1 a07:1 c07:1"; stTotal != 5 || got != want || stA07 == nil || stA07.Visits != 1 {
		t.Fatalf("state, day served: total %d, rows %s, a07 profile %+v; want 5 identities %q and a07 with 1 visit",
			stTotal, got, stA07, want)
	}
}
