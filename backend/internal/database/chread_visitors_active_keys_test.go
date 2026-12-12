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

// TestVisitorActiveKeysRouteThroughClickHouse: with the visitors surface on, ActiveVisitorKeys
// (the roster's "on the site now" dots and count) reads the CDC mirror (database.
// VisitorActiveKeysCHSQL) and must return exactly the Postgres statement's identities: a session
// outside the 30-minute lookback, a session the tracker did not list, excluded and convicted
// events never resolve; two visitor ids in one session resolve to the smaller; a session without
// one resolves to itself; two active sessions of one visitor give one identity.
func TestVisitorActiveKeysRouteThroughClickHouse(t *testing.T) {
	c, siteID := rrSetup(t)
	cc := chClient(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	ev := func(session, visitor string, ago time.Duration) string {
		return rrSeedEvent(t, c, siteID, rrEvent{sessionID: session, visitorID: visitor, path: "/", ts: now.Add(-ago)})
	}
	ev(hexKey("a1"), hexKey("f1"), 2*time.Minute)
	ev(hexKey("a2"), hexKey("e2"), 3*time.Minute) // two visitor ids: the smaller (0e2) wins
	ev(hexKey("a2"), hexKey("0e2"), 2*time.Minute)
	ev(hexKey("a3"), "", time.Minute)              // no visitor id: the session is the identity
	ev(hexKey("a4"), hexKey("f4"), 4*time.Minute)  // a4 and a5: one visitor, two sessions
	ev(hexKey("a5"), hexKey("f4"), time.Minute)    //
	ev(hexKey("a6"), hexKey("f6"), 45*time.Minute) // outside the 30-minute lookback
	ev(hexKey("a7"), hexKey("f7"), time.Minute)    // active, but not in the tracker's list
	mustMarkExcluded(t, c, ev(hexKey("a8"), hexKey("f8"), time.Minute))
	conv := ev(hexKey("a9"), hexKey("f9"), time.Minute)
	mustMarkConvicted(t, c, siteID, hexKey("a9"), conv)
	chLoadSiteFixture(t, c, chRawConn(t), siteID)

	sessions := []string{hexKey("a1"), hexKey("a2"), hexKey("a3"), hexKey("a4"), hexKey("a5"), hexKey("a6"),
		hexKey("a8"), hexKey("a9"), hexKey("zz")}
	keys := func(m map[string]bool) []string {
		var out []string
		for k := range m {
			out = append(out, k)
		}
		sort.Strings(out)
		return out
	}

	pg, err := c.ActiveVisitorKeys(ctx, siteID, sessions, now)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{hexKey("0e2"), hexKey("a3"), hexKey("f1"), hexKey("f4")}
	if got := keys(pg); len(got) != len(want) || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] || got[3] != want[3] {
		t.Fatalf("Postgres oracle = %v, want %v (hand-computed)", got, want)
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

	okBefore := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(database.CHVisitorsSurface, "clickhouse", "ok"))
	errBefore := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(database.CHVisitorsSurface, "clickhouse", "error"))
	ch, err := c.ActiveVisitorKeys(analytics.WithSurface(ctx, database.CHVisitorsSurface), siteID, sessions, now)
	if err != nil {
		t.Fatal(err)
	}
	if ok := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(database.CHVisitorsSurface, "clickhouse", "ok")); ok != okBefore+1 {
		t.Fatalf("clickhouse ok %v → %v: the read was not served by ClickHouse", okBefore, ok)
	}
	if e := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(database.CHVisitorsSurface, "clickhouse", "error")); e != errBefore {
		t.Fatalf("clickhouse error %v → %v", errBefore, e)
	}
	if got, want := keys(ch), keys(pg); len(got) != len(want) || mustJSON(got) != mustJSON(want) {
		t.Fatalf("ClickHouse %v, Postgres %v", got, want)
	}

	// No session listed: no query on either engine.
	if m, err := c.ActiveVisitorKeys(analytics.WithSurface(ctx, database.CHVisitorsSurface), siteID, nil, now); err != nil || len(m) != 0 {
		t.Fatalf("empty session list: %v %v", m, err)
	}
}
