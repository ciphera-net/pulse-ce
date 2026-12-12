package database_test

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// PULSE-306 part 2: with the visitors surface on, the roster's keyed reads — the page's whole-range
// numbers and its attributes (VisitorAttributes), the profile and the visit list — read the closed
// days' visits from per-day state (ds_visit) and today's raw, and must equal the Postgres
// statements: visits across days merged, visits split by a gap over 30 minutes, a
// custom-event-only visit, a NULL referrer, the latest visit's dimensions, the first touch, and
// engaged / legacy / unmeasured durations.
func TestVisitorKeyedReadsRouteThroughClickHouse(t *testing.T) {
	chAddr(t) // ClickHouse-backed: skip before seeding Postgres when it is absent
	c, siteID := rrSetup(t)
	ctx := context.Background()
	ev := func(session, visitor, name, path, ref, country, device string, ts time.Time) {
		rrSeedEvent(t, c, siteID, rrEvent{sessionID: session, visitorID: visitor, eventName: name, path: path,
			referrer: ref, country: country, deviceType: device, browser: "Firefox", ts: ts})
	}
	// evd seeds a pageview with duration beacons: engaged (tracker >= v1.2.0) or legacy wall-clock +
	// visible (older trackers); nil = none.
	evd := func(session, visitor, path string, ts time.Time, engaged, legacy, visible *float64) {
		rrSeedEvent(t, c, siteID, rrEvent{sessionID: session, visitorID: visitor, path: path, country: "BE",
			deviceType: "desktop", browser: "Firefox", ts: ts, engagedDuration: engaged, duration: legacy, visibleDuration: visible})
	}
	d2, d1, today := rrDayStart(2), rrDayStart(1), rrDayStart(0)
	at := func(d time.Time, h int) time.Time { return d.Add(time.Duration(h) * time.Hour) }
	// Exact offsets from ONE base instant (rrTodayTS is per call, so two calls are microseconds
	// further apart than their nominal gap — which cannot tell a 30-minute threshold from a 2-hour
	// one).
	base := rrTodayTS(5 * time.Hour)
	off := func(m int) time.Time { return base.Add(time.Duration(m) * time.Minute) }
	// Visitor k1: two closed days and today. Today, visit A: two pageviews 10 min apart, the first
	// carrying the referrer; visit B after a 31-minute gap, its events' dimensions changing, and a
	// 29-minute gap inside it.
	ev(hexKey("s1"), hexKey("k1"), "pageview", "/a", "https://first.example", "BE", "desktop", at(d2, 9))
	ev(hexKey("s2"), hexKey("k1"), "pageview", "/b", "", "NL", "desktop", at(d1, 10))
	ev(hexKey("s3"), hexKey("k1"), "pageview", "/c", "https://late.example", "BE", "desktop", off(0))
	ev(hexKey("s3"), hexKey("k1"), "pageview", "/c2", "", "NL", "desktop", off(10))
	ev(hexKey("s3"), hexKey("k1"), "pageview", "/d", "", "DE", "mobile", off(41))
	ev(hexKey("s3"), hexKey("k1"), "signup", "/d", "", "DE", "tablet", off(42))
	ev(hexKey("s3"), hexKey("k1"), "pageview", "/e", "", "FR", "tablet", off(71))
	// Visitor k2: today only; a custom event, then a pageview EXACTLY 1800 s later: one visit.
	ev(hexKey("s4"), hexKey("k2"), "download", "/x", "", "FR", "tablet", off(120))
	ev(hexKey("s4"), hexKey("k2"), "pageview", "/y", "", "FR", "tablet", off(150))
	// Visitor k5: durations. Closed day: an engaged beacon, then a legacy beacon capped by visible
	// time. Today: two visits — the first measured (engaged 40 s, then a page with no beacon whose
	// time is the 90 s gap), the second a lone unbeaconed pageview (unmeasured: kept out of the
	// average).
	evd(hexKey("s7"), hexKey("k5"), "/p1", at(d1, 8), rrF64(12), nil, nil)
	evd(hexKey("s7"), hexKey("k5"), "/p2", at(d1, 8).Add(2*time.Minute), nil, rrF64(900), rrF64(45))
	evd(hexKey("s8"), hexKey("k5"), "/q1", off(200), rrF64(40), nil, nil)
	evd(hexKey("s8"), hexKey("k5"), "/q2", off(200).Add(30*time.Second), nil, nil, nil)
	evd(hexKey("s8"), hexKey("k5"), "/q3", off(200).Add(2*time.Minute), nil, nil, nil)
	evd(hexKey("s8"), hexKey("k5"), "/q4", off(260), nil, nil, nil)
	// Visitor k3: closed day only. Visitor without visitor_id: the session is the key.
	ev(hexKey("s5"), hexKey("k3"), "pageview", "/z", "https://z.example", "US", "desktop", at(d1, 15))
	ev(hexKey("s6"), "", "pageview", "/n", "", "", "desktop", rrTodayTS(time.Hour))
	vsLoadAndBuild(t, c, siteID, rrTZ, rrLoc, []time.Time{d2, d1})

	type answer struct {
		rows  []database.VisitorListRow
		total int
		attrs map[string]database.VisitorAttrs
	}
	read := func(ctx context.Context, start time.Time, order string) answer {
		t.Helper()
		sort := "last_seen"
		if order == "asc" {
			sort = "first_seen"
		}
		rows, total, err := c.ListVisitors(ctx, database.VisitorListParams{SiteID: siteID, Timezone: rrTZ,
			Start: start, End: rrLiveEnd(today), Sort: sort, Order: order, Page: 1, PageSize: 50})
		if err != nil {
			t.Fatal(err)
		}
		keys := make([]string, len(rows))
		for i, r := range rows {
			keys[i] = r.VisitorKey
		}
		attrs, err := c.VisitorAttributes(ctx, siteID, rrTZ, start, rrLiveEnd(today), keys)
		if err != nil {
			t.Fatal(err)
		}
		return answer{rows, total, attrs}
	}

	type rng struct {
		label        string
		start        time.Time
		order        string
		wantVisitors int
	}
	ranges := []rng{{"today", today, "desc", 4}, {"three days, last seen", d2, "desc", 5}, {"three days, first seen", d2, "asc", 5}}
	// The three-day counts take k1 (d2, d1 and today) as one row: true only while those days share a
	// month (vsOneMonth). Today's checks, and the engine comparisons below, run every day.
	oneMonth := vsOneMonth(t, d2)
	pg := map[string]answer{}
	for _, r := range ranges {
		pg[r.label] = read(ctx, r.start, r.order)
		if (r.start.Equal(today) || oneMonth) && pg[r.label].total != r.wantVisitors {
			t.Fatalf("%s: Postgres total %d, want %d", r.label, pg[r.label].total, r.wantVisitors)
		}
	}
	// Sanity on the Postgres answer itself, so two equally wrong engines cannot pass.
	k1 := pg["three days, last seen"].attrs[hexKey("k1")]
	if oneMonth && (k1.Country == nil || *k1.Country != "FR" || k1.DeviceType == nil || *k1.DeviceType != "tablet" ||
		k1.EntryPath == nil || *k1.EntryPath != "/a" || k1.Referrer == nil || *k1.Referrer != "https://first.example") {
		t.Fatalf("k1 attributes %+v", k1)
	}
	for _, r := range pg["three days, last seen"].rows {
		if oneMonth && r.VisitorKey == hexKey("k1") && (r.Visits != 4 || r.Pageviews != 6 || r.Events != 1) {
			t.Fatalf("k1 row %+v, want 4 visits, 6 pageviews, 1 event", r)
		}
		if r.VisitorKey == hexKey("k2") && (r.Visits != 1 || r.Pageviews != 1 || r.Events != 1) {
			t.Fatalf("k2 row %+v, want 1 visit (a gap of exactly 1800 s continues it)", r)
		}
	}
	// Today alone: k1's first touch is visit A's FIRST pageview, its dimensions visit B's LAST event.
	if k1 := pg["today"].attrs[hexKey("k1")]; k1.EntryPath == nil || *k1.EntryPath != "/c" || k1.Referrer == nil ||
		*k1.Referrer != "https://late.example" || k1.Country == nil || *k1.Country != "FR" {
		t.Fatalf("k1 today attributes %+v", k1)
	}

	cc := vsStateClient(t)
	resolver := chread.NewClient(chread.Config{Client: cc, Surfaces: map[string]config.CHReadMode{database.CHVisitorsSurface: config.CHReadOn}})
	tagged := analytics.WithSurface(ctx, database.CHVisitorsSurface)

	for _, r := range ranges {
		okBefore := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(database.CHVisitorsSurface, "clickhouse", "ok"))
		got := read(tagged, r.start, r.order)
		okAfter := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(database.CHVisitorsSurface, "clickhouse", "ok"))
		// the roster (total + walk + its keys' visits) + the attributes: two routed reads
		if okAfter != okBefore+2 {
			t.Errorf("%s: %v ClickHouse-served reads, want 2", r.label, okAfter-okBefore)
		}
		want := pg[r.label]
		// Compared as the wire sees them: Postgres hands back its instants in Etc/UTC, ClickHouse in
		// UTC — the same instants and the same JSON, but different *time.Location values.
		if got.total != want.total || mustJSON(got.rows) != mustJSON(want.rows) {
			t.Errorf("%s rows:\n  postgres:   %d %s\n  clickhouse: %d %s", r.label, want.total, fmtRows(want.rows), got.total, fmtRows(got.rows))
		}
		if !reflect.DeepEqual(got.attrs, want.attrs) {
			t.Errorf("%s attributes:\n  postgres:   %s\n  clickhouse: %s", r.label, fmtAttrs(want.attrs), fmtAttrs(got.attrs))
		}
	}

	// Part 3: the profile and the visit list for each key, today and three days, page sizes that
	// split the visits. Postgres first (untagged), then the same calls through ClickHouse.
	type keyed struct {
		profile string
		visits  []string
	}
	keysUnder := []string{hexKey("k1"), hexKey("k2"), hexKey("k5"), hexKey("s6"), hexKey("k3")}
	readKeyed := func(ctx context.Context) map[string]keyed {
		t.Helper()
		out := map[string]keyed{}
		for _, start := range []time.Time{today, d2} {
			for _, k := range keysUnder {
				p, err := c.GetVisitorProfile(ctx, siteID, rrTZ, k, start, rrLiveEnd(today))
				if err != nil {
					t.Fatal(err)
				}
				kk := keyed{profile: profileWire(p)}
				for _, ps := range [][2]int{{1, 2}, {2, 2}, {1, 50}} {
					rows, total, err := c.ListVisitorVisits(ctx, siteID, rrTZ, k, start, rrLiveEnd(today), ps[0], ps[1])
					if err != nil {
						t.Fatal(err)
					}
					kk.visits = append(kk.visits, fmt.Sprintf("p%d/%d total=%d %s", ps[0], ps[1], total, mustJSON(rows)))
				}
				out[start.Format("01-02")+" "+k[:4]] = kk
			}
		}
		return out
	}
	database.SetCHReadModeResolver(nil)
	pgKeyed := readKeyed(ctx)
	database.SetCHReadModeResolver(resolver)
	okBefore := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(database.CHVisitorsSurface, "clickhouse", "ok"))
	chKeyed := readKeyed(tagged)
	if n := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(database.CHVisitorsSurface, "clickhouse", "ok")) - okBefore; n < float64(2*len(keysUnder)*4) {
		t.Errorf("profile/visits: %v ClickHouse-served reads, want %d", n, 2*len(keysUnder)*4)
	}
	for k, want := range pgKeyed {
		got := chKeyed[k]
		if got.profile != want.profile {
			t.Errorf("%s profile:\n  postgres:   %s\n  clickhouse: %s", k, want.profile, got.profile)
		}
		if !reflect.DeepEqual(got.visits, want.visits) {
			t.Errorf("%s visits:\n  postgres:   %v\n  clickhouse: %v", k, want.visits, got.visits)
		}
	}
	// Sanity on Postgres: k5 today has two visits; the first is 30 s (engaged 40 s capped at the
	// 30 s gap) + 90 s (no beacon: the gap) and the last page (a 58-minute gap: no time); the second
	// is unmeasured, so the average is 120.
	if p := pgKeyed[today.Format("01-02")+" "+hexKey("k5")[:4]].profile; !strings.Contains(p, `"visits":2`) || !strings.Contains(p, "avg=120") {
		t.Fatalf("k5 today profile %s, want 2 visits averaging 120 s", p)
	}
}

// profileWire renders a profile as the wire carries it, the average to 9 significant digits
// (Postgres's AVG and a Go mean may differ in the last bit; the plan's tolerance is 1e-9 relative).
func profileWire(p *database.VisitorProfile) string {
	if p == nil {
		return "null"
	}
	q := *p
	avg := "null"
	if q.AvgVisitSeconds != nil {
		avg = fmt.Sprintf("%.9g", *q.AvgVisitSeconds)
		q.AvgVisitSeconds = nil
	}
	return mustJSON(q) + " avg=" + avg
}

func fmtRows(rs []database.VisitorListRow) string {
	s := ""
	for _, r := range rs {
		s += fmt.Sprintf("[%s %s %s..%s v%d p%d e%d] ", r.VisitorKey[:4], r.Month, r.FirstSeen.UTC().Format(time.RFC3339Nano),
			r.LastSeen.UTC().Format(time.RFC3339Nano), r.Visits, r.Pageviews, r.Events)
	}
	return s
}

func fmtAttrs(m map[string]database.VisitorAttrs) string {
	p := func(s *string) string {
		if s == nil {
			return "∅"
		}
		return *s
	}
	s := ""
	for k, a := range m {
		s += fmt.Sprintf("[%s %s/%s/%s/%s entry=%s ref=%s] ", k[:4], p(a.Country), p(a.DeviceType), p(a.Browser), p(a.City), p(a.EntryPath), p(a.Referrer))
	}
	return s
}

func mustJSON(v any) string { b, _ := json.Marshal(v); return string(b) }
