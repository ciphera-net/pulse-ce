package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// TestCHVisitorEventsEquivalence (PULSE-306, the visit trail): with the visitors surface on,
// ListVisitEvents reads the visit's steps from ClickHouse (VisitEventsCHSQL) and must equal the
// Postgres statement, field for field and in the same order:
//   - two visits of one session split by a 31-minute gap (visit_no 1 and 2);
//   - a same-timestamp tie between two custom events whose order differs between byte order and
//     the database's en_US collation ("Signup" vs "outbound_click"): both engines order by bytes;
//   - a pageview tied with custom events (pageview first);
//   - custom-event properties, including a JSON null (rendered "null");
//   - engaged, legacy (wall-clock capped by visible) and missing beacons, and a scroll depth;
//   - an excluded row, never shown;
//   - the visitor key is part of the filter: the wrong key returns nothing;
//   - a session without visitor_id is keyed by its session id;
//   - a page (LIMIT/OFFSET) carries the visit's full total.
//
// Mutations: drop COLLATE "C" from VisitStepOrder, or toString(id)/event_name from the ClickHouse
// ORDER BY, and the tie case differs; drop the vkey filter and the wrong-key case returns rows.
func TestCHVisitorEventsEquivalence(t *testing.T) {
	c, siteID := rrSetup(t)
	cc := chClient(t)
	ctx := context.Background()

	k1, s1, s2 := hexKey("ve1"), hexKey("vs1"), hexKey("vs2")
	base := rrTodayTS(5 * time.Hour)
	at := func(sec int) time.Time { return base.Add(time.Duration(sec) * time.Second) }
	seed := func(e rrEvent) string { return rrSeedEvent(t, c, siteID, e) }
	setProps := func(id, props string) {
		t.Helper()
		if _, err := c.DB().Exec(`UPDATE events SET properties = $2::jsonb WHERE id = $1`, id, props); err != nil {
			t.Fatal(err)
		}
	}

	// Visit 1 of s1.
	seed(rrEvent{sessionID: s1, visitorID: k1, path: "/a", ts: at(0), engagedDuration: rrF64(12), scrollDepth: rrF64(80)})
	signup := seed(rrEvent{sessionID: s1, visitorID: k1, eventName: "Signup", path: "/a", ts: at(10)})
	setProps(signup, `{"plan": "pro", "n": 3, "flag": null}`)
	seed(rrEvent{sessionID: s1, visitorID: k1, eventName: "outbound_click", path: "/a", ts: at(10)})
	seed(rrEvent{sessionID: s1, visitorID: k1, path: "/b", ts: at(10)})
	excludedID := seed(rrEvent{sessionID: s1, visitorID: k1, path: "/excluded", ts: at(20)})
	if _, err := c.DB().Exec(`UPDATE events SET excluded = true WHERE id = $1`, excludedID); err != nil {
		t.Fatal(err)
	}
	seed(rrEvent{sessionID: s1, visitorID: k1, path: "/c", ts: at(70), duration: rrF64(900), visibleDuration: rrF64(45)})
	// Visit 2 of s1, after a 31-minute gap.
	seed(rrEvent{sessionID: s1, visitorID: k1, path: "/d", ts: at(70 + 31*60)})
	seed(rrEvent{sessionID: s1, visitorID: k1, eventName: "download", path: "/d", ts: at(70 + 32*60)})
	// s2: no visitor_id, so the session is the key.
	seed(rrEvent{sessionID: s2, path: "/n", ts: at(100)})

	chLoadSiteFixture(t, c, chRawConn(t), siteID)

	today := rrDayStart(0)
	start, end := today, rrLiveEnd(today)
	type q struct {
		label         string
		key, session  string
		visitNo       int
		limit, offset int
		wantTotal     int
	}
	cases := []q{
		{"visit 1", k1, s1, 1, 50, 0, 5},
		{"visit 2", k1, s1, 2, 50, 0, 2},
		{"visit 1, a page", k1, s1, 1, 2, 1, 5},
		{"wrong visitor key", hexKey("vex"), s1, 1, 50, 0, 0},
		{"session as key", s2, s2, 1, 50, 0, 1},
	}
	type answer struct {
		rows  []database.VisitEvent
		total int
	}
	read := func(ctx context.Context, x q) answer {
		t.Helper()
		rows, total, err := c.ListVisitEvents(ctx, siteID, x.key, x.session, x.visitNo, start, end, x.limit, x.offset)
		if err != nil {
			t.Fatalf("%s: %v", x.label, err)
		}
		return answer{rows, total}
	}

	pg := map[string]answer{}
	for _, x := range cases {
		pg[x.label] = read(ctx, x)
		if pg[x.label].total != x.wantTotal {
			t.Fatalf("%s: Postgres total %d, want %d (%s)", x.label, pg[x.label].total, x.wantTotal, mustJSON(pg[x.label].rows))
		}
	}
	// Sanity on the Postgres answer itself, so two equally wrong engines cannot pass.
	v1 := pg["visit 1"].rows
	order := make([]string, len(v1))
	for i, e := range v1 {
		order[i] = e.EventName + ":" + *e.Path
	}
	if got, want := mustJSON(order), mustJSON([]string{"pageview:/a", "pageview:/b", "Signup:/a", "outbound_click:/a", "pageview:/c"}); got != want {
		t.Fatalf("Postgres visit 1 order %s, want %s (pageview first on a tie, then event names in BYTE order)", got, want)
	}
	if v1[2].Properties["plan"] != "pro" || v1[2].Properties["n"] != "3" || v1[2].Properties["flag"] != "null" {
		t.Fatalf("Postgres Signup properties %+v", v1[2].Properties)
	}
	if v1[0].Duration == nil || *v1[0].Duration != 12 || v1[0].ScrollDepth == nil || *v1[0].ScrollDepth != 80 {
		t.Fatalf("Postgres /a dwell/scroll %+v", v1[0])
	}
	if v1[4].Duration == nil || *v1[4].Duration != 45 {
		t.Fatalf("Postgres /c dwell %v, want 45 (legacy 900 capped by visible 45)", v1[4].Duration)
	}

	cc.StartAvailabilityProbe(25*time.Millisecond, 2*time.Second)
	for deadline := time.Now().Add(5 * time.Second); !cc.Available() && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if !cc.Available() {
		t.Fatal("setup: chdash.Client never became Available()")
	}
	database.SetVisitorCHArms(cc.VisitorCHArms(30*time.Second, 2*time.Second))
	database.SetCHReadModeResolver(chread.NewClient(chread.Config{Client: cc, Surfaces: map[string]config.CHReadMode{database.CHVisitorsSurface: config.CHReadOn}}))
	t.Cleanup(func() { database.SetVisitorCHArms(nil); database.SetCHReadModeResolver(nil) })
	tagged := analytics.WithSurface(ctx, database.CHVisitorsSurface)

	for _, x := range cases {
		okBefore := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(database.CHVisitorsSurface, "clickhouse", "ok"))
		got := read(tagged, x)
		if okAfter := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(database.CHVisitorsSurface, "clickhouse", "ok")); okAfter < okBefore+1 {
			t.Errorf("%s: not served by ClickHouse", x.label)
		}
		want := pg[x.label]
		// Compared as the wire sees them (Postgres hands back Etc/UTC instants, ClickHouse UTC).
		if got.total != want.total || mustJSON(got.rows) != mustJSON(want.rows) {
			t.Errorf("%s:\n  postgres:   %d %s\n  clickhouse: %d %s", x.label, want.total, mustJSON(want.rows), got.total, mustJSON(got.rows))
		}
	}
}
