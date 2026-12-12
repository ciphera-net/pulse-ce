package database_test

import (
	"context"
	"sort"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// pathCensusFixture seeds one site's pageviews for the census: duplicates, a grouped row whose
// raw_path is its true source, a custom event, an excluded pageview and one older than the
// cutoff. It returns the cutoff and the Postgres answer's expected set.
func pathCensusFixture(t *testing.T, c *database.Client, siteID string) (time.Time, []string) {
	t.Helper()
	base := rrTodayTS(4 * time.Hour)
	at := func(m int) time.Time { return base.Add(time.Duration(m) * time.Minute) }
	seed := func(e rrEvent) string { return rrSeedEvent(t, c, siteID, e) }
	seed(rrEvent{sessionID: hexKey("pc1"), path: "/blog/a1b2c3d4", ts: at(0)})
	seed(rrEvent{sessionID: hexKey("pc1"), path: "/blog/a1b2c3d4", ts: at(1)}) // duplicate path
	seed(rrEvent{sessionID: hexKey("pc2"), path: "/blog/e5f6a7b8", ts: at(2)})
	seed(rrEvent{sessionID: hexKey("pc2"), path: "/pricing", ts: at(3)})
	grouped := seed(rrEvent{sessionID: hexKey("pc3"), path: "/item/:id", ts: at(4)})
	if _, err := c.DB().Exec(`UPDATE events SET raw_path = '/item/9f8e7d6c' WHERE id = $1`, grouped); err != nil {
		t.Fatal(err)
	}
	seed(rrEvent{sessionID: hexKey("pc3"), eventName: "signup", path: "/custom/only", ts: at(5)})
	excluded := seed(rrEvent{sessionID: hexKey("pc4"), path: "/excluded/path", ts: at(6)})
	if _, err := c.DB().Exec(`UPDATE events SET excluded = true WHERE id = $1`, excluded); err != nil {
		t.Fatal(err)
	}
	since := base.Add(-time.Hour)
	seed(rrEvent{sessionID: hexKey("pc5"), path: "/too/old", ts: since.Add(-time.Minute)})
	chLoadSiteFixture(t, c, chRawConn(t), siteID)
	return since, []string{"/blog/a1b2c3d4", "/blog/e5f6a7b8", "/item/9f8e7d6c", "/pricing"}
}

func installPathCensusCH(t *testing.T) {
	t.Helper()
	cc := chClient(t)
	cc.StartAvailabilityProbe(25*time.Millisecond, 2*time.Second)
	for deadline := time.Now().Add(5 * time.Second); !cc.Available() && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if !cc.Available() {
		t.Fatal("setup: chdash.Client never became Available()")
	}
	database.SetPathCensusCHArm(cc.PathCensusCHArm(30*time.Second, 2*time.Second))
	database.SetCHReadModeResolver(chread.NewClient(chread.Config{Client: cc, Surfaces: map[string]config.CHReadMode{database.CHPathCardinalitySurface: config.CHReadOn}}))
	t.Cleanup(func() { database.SetPathCensusCHArm(nil); database.SetCHReadModeResolver(nil) })
}

func sortedPaths(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
}

// TestCHPathCensusEquivalence (PULSE-236 D4): the census read on ClickHouse returns the same SET
// of distinct source paths as the Postgres statement — duplicates collapsed, raw_path preferred
// over path for a grouped row, custom events, excluded rows and rows before the cutoff left out —
// and both honour the distinct cap. Mutations: drop the raw_path coalesce, the event_name or the
// excluded filter from PathCensusCHSQL and the sets differ.
func TestCHPathCensusEquivalence(t *testing.T) {
	c, siteID := rrSetup(t)
	since, want := pathCensusFixture(t, c, siteID)
	ctx := context.Background()

	pg, err := c.PathCensus(ctx, siteID, since, 1_000_000, 200_001) // untagged: Postgres
	if err != nil {
		t.Fatal(err)
	}
	if got := sortedPaths(pg); mustJSON(got) != mustJSON(want) {
		t.Fatalf("Postgres census %v, want %v", got, want)
	}

	installPathCensusCH(t)
	tagged := analytics.WithSurface(ctx, database.CHPathCardinalitySurface)
	before := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(database.CHPathCardinalitySurface, "clickhouse", "ok"))
	ch, err := c.PathCensus(tagged, siteID, since, 1_000_000, 200_001)
	if err != nil {
		t.Fatal(err)
	}
	if after := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(database.CHPathCardinalitySurface, "clickhouse", "ok")); after != before+1 {
		t.Fatalf("path_cardinality clickhouse ok %v → %v: not served by ClickHouse", before, after)
	}
	if mustJSON(sortedPaths(ch)) != mustJSON(sortedPaths(pg)) {
		t.Fatalf("census differs:\n  postgres:   %v\n  clickhouse: %v", sortedPaths(pg), sortedPaths(ch))
	}

	// The distinct cap: both engines return exactly that many paths.
	pg2, err := c.PathCensus(ctx, siteID, since, 1_000_000, 2)
	if err != nil {
		t.Fatal(err)
	}
	ch2, err := c.PathCensus(tagged, siteID, since, 1_000_000, 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(pg2) != 2 || len(ch2) != 2 {
		t.Fatalf("distinct cap 2: postgres %v, clickhouse %v", pg2, ch2)
	}
}

// TestPathCensusRoutesThroughClickHouse: a source path only ClickHouse holds appears in the census
// only when the surface is on — proof the answer came from ClickHouse, which a silent Postgres
// fallback could never produce.
func TestPathCensusRoutesThroughClickHouse(t *testing.T) {
	c, siteID := rrSetup(t)
	since, _ := pathCensusFixture(t, c, siteID)
	ctx := context.Background()
	const marker = "/chonly/d4marker1"
	ch := chRawConn(t)
	// The marker goes INSIDE the census window, not at now(): the fixture's window starts at
	// rrTodayTS(4h)-1h, and rrTodayTS floors its anchor at 06:30 site-local time, so between
	// 00:00 and 06:30 Brussels (22:00-04:30 UTC) `since` lies hours after now() and a marker at
	// now() was outside the window — this test failed every night and blocked deploys
	// (07-10-2026, pipelines 2514 and 2520).
	if _, err := ch.ExecContext(ctx, `INSERT INTO pulse.events (id, site_id, session_id, event_name, path, device_type, timestamp, excluded, _version, _deleted)
		VALUES ({id:UUID}, {site:UUID}, {sess:String}, 'pageview', {path:String}, 'desktop', {ts:DateTime64(6)}, false, 1, 0)`,
		chdriver.Named("id", uuid.New().String()), chdriver.Named("site", siteID), chdriver.Named("sess", hexKey("pcx")), chdriver.Named("path", marker),
		chdriver.Named("ts", since.Add(30*time.Minute).UTC())); err != nil {
		t.Fatal(err)
	}
	has := func(paths []string) bool {
		for _, p := range paths {
			if p == marker {
				return true
			}
		}
		return false
	}
	tagged := analytics.WithSurface(ctx, database.CHPathCardinalitySurface)

	off, err := c.PathCensus(tagged, siteID, since, 1_000_000, 200_001) // no resolver installed: Postgres
	if err != nil {
		t.Fatal(err)
	}
	if has(off) || len(off) == 0 {
		t.Fatalf("surface off: %v — want the Postgres census (non-empty, no ClickHouse-only path)", off)
	}
	installPathCensusCH(t)
	on, err := c.PathCensus(tagged, siteID, since, 1_000_000, 200_001)
	if err != nil {
		t.Fatal(err)
	}
	if !has(on) {
		t.Fatalf("surface on: %v lacks the ClickHouse-only path — not served by ClickHouse", on)
	}
}
