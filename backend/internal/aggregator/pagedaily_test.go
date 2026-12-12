package aggregator_test

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/aggregator"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/google/uuid"
)

// seedPageviewAt seeds one pageview on a NAMED path for a NAMED session, so a
// test can control the (path, session) grid page_daily is grouped by. The
// existing helpers both hard-code path '/'.
func seedPageviewAt(t *testing.T, c *database.Client, siteID, sessionID, path string, ts time.Time, excluded bool) string {
	t.Helper()
	id := uuid.New().String()
	_, err := c.DB().Exec(`
		INSERT INTO events (id, site_id, session_id, event_name, path, device_type, browser, timestamp, excluded)
		VALUES ($1, $2, $3, 'pageview', $4, 'desktop', 'Firefox', $5, $6)`,
		id, siteID, sessionID, path, ts, excluded,
	)
	if err != nil {
		t.Fatalf("seed pageview %s: %v", path, err)
	}
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM events WHERE id = $1`, id) })
	return id
}

// readPageDaily returns (siteID, day)'s page_daily rows as the aggregator wrote them, path ->
// {pageviews, visitors}. page_daily is a ClickHouse table only since the Postgres table was
// retired; these tests read the in-memory writer the aggregator wrote to (dbtesting.MemPageDaily),
// and the ClickHouse writer itself is proven by chread_page_daily_readers_test.go.
func readPageDaily(t *testing.T, pd *dbtesting.MemPageDaily, siteID, day string) map[string][2]int {
	t.Helper()
	out := map[string][2]int{}
	for p, r := range pd.Day(siteID, day) {
		out[p] = [2]int{int(r.Pageviews), int(r.Visitors)}
	}
	return out
}

// TestPageDailyWritesPerPathCounts is the basic shape: one row per path, with
// pageviews counting events and visitors counting DISTINCT sessions.
//
// MUTATION CHECK: change COUNT(DISTINCT session_id) to COUNT(*) in database.PageDailyRowsSQL
// and /blog's visitors becomes 3 instead of 2.
func TestPageDailyWritesPerPathCounts(t *testing.T) {
	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	ensurePartitions(t, c)
	pd := dbtesting.UseMemPageDaily(t)

	today := time.Now().UTC().Truncate(24 * time.Hour)
	day := today.Format("2006-01-02")
	s1, s2 := uuid.New().String(), uuid.New().String()

	// /blog: 3 pageviews from 2 sessions. /about: 1 pageview from 1 session.
	seedPageviewAt(t, c, site.ID, s1, "/blog", today.Add(9*time.Hour), false)
	seedPageviewAt(t, c, site.ID, s1, "/blog", today.Add(10*time.Hour), false)
	seedPageviewAt(t, c, site.ID, s2, "/blog", today.Add(11*time.Hour), false)
	seedPageviewAt(t, c, site.ID, s2, "/about", today.Add(12*time.Hour), false)

	aggregator.NewAggregator(c, time.Hour).RunOnce(context.Background())

	got := readPageDaily(t, pd, site.ID, day)
	if len(got) != 2 {
		t.Fatalf("page_daily holds %d paths, want 2: %v", len(got), got)
	}
	if got["/blog"] != [2]int{3, 2} {
		t.Errorf("/blog = %v pv/vis, want [3 2] — visitors must be DISTINCT session_id, the day's people count", got["/blog"])
	}
	if got["/about"] != [2]int{1, 1} {
		t.Errorf("/about = %v pv/vis, want [1 1]", got["/about"])
	}
}

// TestPageDailyPageviewsSumToTheDaysPageviews pins the identity the scheduled drift check
// (PreviewRange, run daily by recompute-daily-stats) relies on: a day's page_daily pageviews summed
// over its paths are the day's countable pageviews — the same filter every product read applies.
// It compared against daily_stats.pageviews until that table was retired (D2, PULSE-236).
//
// MUTATION CHECK: drop `event_name = 'pageview'` or `excluded = false` from database.PageDailyRowsSQL
// and the sum stops matching (and PreviewRange reports the day).
func TestPageDailyPageviewsSumToTheDaysPageviews(t *testing.T) {
	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	ensurePartitions(t, c)
	pd := dbtesting.UseMemPageDaily(t)

	today := time.Now().UTC().Truncate(24 * time.Hour)
	day := today.Format("2006-01-02")
	s1, s2 := uuid.New().String(), uuid.New().String()

	seedPageviewAt(t, c, site.ID, s1, "/", today.Add(8*time.Hour), false)
	seedPageviewAt(t, c, site.ID, s1, "/pricing", today.Add(9*time.Hour), false)
	seedPageviewAt(t, c, site.ID, s2, "/pricing", today.Add(10*time.Hour), false)
	// Excluded traffic must be invisible to the rollup.
	seedPageviewAt(t, c, site.ID, s2, "/secret", today.Add(11*time.Hour), true)

	agg := aggregator.NewAggregator(c, time.Hour)
	agg.RunOnce(context.Background())

	rollup, _, err := pd.StoredPageviews(context.Background(), site.ID, today)
	if err != nil {
		t.Fatalf("sum page_daily: %v", err)
	}
	if rollup != 3 {
		t.Fatalf("counted %d pageviews, want 3 — the excluded one must not appear", rollup)
	}
	diffs, err := agg.PreviewRange(context.Background(), site.ID, today, today)
	if err != nil {
		t.Fatalf("PreviewRange: %v", err)
	}
	if len(diffs) != 0 {
		t.Fatalf("PreviewRange reports %+v — page_daily and the live count have drifted", diffs)
	}
	if got := readPageDaily(t, pd, site.ID, day); len(got) != 2 {
		t.Errorf("page_daily holds %d paths, want 2 — /secret is excluded traffic and must have no row at all: %v", len(got), got)
	}
}

// 🔴 TestPageDailyPrunesAPathThatLostItsTraffic is the test this phase exists
// for. A path that disappears from a RECOMPUTED day must lose its row. An
// upsert-only rewrite leaves it behind forever — stale, invisible, and read by
// the decay detector as real history.
//
// It reproduces the real mechanism: the day is aggregated, then the only event
// on /gone is retroactively excluded (which is what a Cerberus conviction does
// to a day already written), then the day is aggregated again inside the 3-day
// rolling window.
//
// MUTATION CHECK: drop the tombstones from database.PageDailyCHDiff and /gone survives with its
// stale count (TestPageDailyCHDualWriteMatchesPostgres proves the same on ClickHouse).
func TestPageDailyPrunesAPathThatLostItsTraffic(t *testing.T) {
	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	ensurePartitions(t, c)
	pd := dbtesting.UseMemPageDaily(t)

	today := time.Now().UTC().Truncate(24 * time.Hour)
	day := today.Format("2006-01-02")
	agg := aggregator.NewAggregator(c, time.Hour)
	ctx := context.Background()

	seedPageviewAt(t, c, site.ID, uuid.New().String(), "/stays", today.Add(9*time.Hour), false)
	goneID := seedPageviewAt(t, c, site.ID, uuid.New().String(), "/gone", today.Add(10*time.Hour), false)

	agg.RunOnce(ctx)
	if got := readPageDaily(t, pd, site.ID, day); len(got) != 2 {
		t.Fatalf("setup: want 2 paths before the conviction, got %v", got)
	}

	// The retroactive conviction, in the form the aggregator actually sees it.
	if _, err := c.DB().Exec(`UPDATE events SET excluded = true WHERE id = $1`, goneID); err != nil {
		t.Fatalf("exclude /gone: %v", err)
	}

	agg.RunOnce(ctx)

	got := readPageDaily(t, pd, site.ID, day)
	if _, still := got["/gone"]; still {
		t.Fatalf("/gone kept its row after losing all its traffic: %v — an upsert-only rewrite defeats the self-heal this table was put on the legacy cycle for", got)
	}
	if got["/stays"] != [2]int{1, 1} {
		t.Errorf("/stays = %v, want [1 1] — the prune must not take paths that still have traffic", got["/stays"])
	}
}

// TestPageDailyRewritesRatherThanAccumulates pins the other half of the same
// property: re-running the cycle must not double a path's counts.
//
// MUTATION CHECK: skip a path the day already holds (write only new paths) and this still
// passes, but TestPageDailyRecountsAfterAnEventIsAdded below does not — which is why both exist.
func TestPageDailyRewritesRatherThanAccumulates(t *testing.T) {
	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	ensurePartitions(t, c)
	pd := dbtesting.UseMemPageDaily(t)

	today := time.Now().UTC().Truncate(24 * time.Hour)
	day := today.Format("2006-01-02")
	agg := aggregator.NewAggregator(c, time.Hour)

	seedPageviewAt(t, c, site.ID, uuid.New().String(), "/", today.Add(9*time.Hour), false)
	agg.RunOnce(context.Background())
	agg.RunOnce(context.Background())
	agg.RunOnce(context.Background())

	if got := readPageDaily(t, pd, site.ID, day); got["/"] != [2]int{1, 1} {
		t.Fatalf("/ = %v after three cycles, want [1 1] — the rewrite is accumulating", got["/"])
	}
}

// TestPageDailyRecountsAfterAnEventIsAdded pins that a rewrite actually UPDATES a path. Without it,
// writing only new paths would pass the no-accumulation test above while freezing every path's
// first-ever count forever.
func TestPageDailyRecountsAfterAnEventIsAdded(t *testing.T) {
	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	ensurePartitions(t, c)
	pd := dbtesting.UseMemPageDaily(t)

	today := time.Now().UTC().Truncate(24 * time.Hour)
	day := today.Format("2006-01-02")
	agg := aggregator.NewAggregator(c, time.Hour)

	seedPageviewAt(t, c, site.ID, uuid.New().String(), "/", today.Add(9*time.Hour), false)
	agg.RunOnce(context.Background())

	seedPageviewAt(t, c, site.ID, uuid.New().String(), "/", today.Add(10*time.Hour), false)
	agg.RunOnce(context.Background())

	if got := readPageDaily(t, pd, site.ID, day); got["/"] != [2]int{2, 2} {
		t.Fatalf("/ = %v after a second event, want [2 2] — the upsert is not updating", got["/"])
	}
}

// TestPageDailyLeavesUnchangedRowsUnwritten pins PULSE-193: the minute cycle
// recomputes every path of the day, and on a site whose paths are mostly unique
// rewriting every one of them every minute was ~49,600 row writes a minute,
// enough to saturate postgres-main's volume and stall the server when the table lived there. A
// path whose numbers did not change must not be written at all, while a path that gained traffic
// still is: the day's second write carries exactly one changed path.
//
// MUTATION CHECK: make database.PageDailyCHDiff return every path of next and the second write
// reports 2 changed paths (TestPageDailyCHDualWriteMatchesPostgres proves the same on ClickHouse).
func TestPageDailyLeavesUnchangedRowsUnwritten(t *testing.T) {
	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	ensurePartitions(t, c)
	pd := dbtesting.UseMemPageDaily(t)

	today := time.Now().UTC().Truncate(24 * time.Hour)
	day := today.Format("2006-01-02")
	agg := aggregator.NewAggregator(c, time.Hour)

	seedPageviewAt(t, c, site.ID, uuid.New().String(), "/still", today.Add(9*time.Hour), false)
	seedPageviewAt(t, c, site.ID, uuid.New().String(), "/growing", today.Add(9*time.Hour), false)
	agg.RunOnce(context.Background())
	if w, ok := pd.LastWrite(site.ID, day); !ok || w.Upserted != 2 {
		t.Fatalf("first write = %+v (found %v), want 2 new paths", w, ok)
	}

	seedPageviewAt(t, c, site.ID, uuid.New().String(), "/growing", today.Add(10*time.Hour), false)
	agg.RunOnce(context.Background())

	w, ok := pd.LastWrite(site.ID, day)
	if !ok || w.Upserted != 1 || w.Tombstoned != 0 {
		t.Errorf("second write = %+v, want exactly 1 changed path (/growing) and no tombstone: every unchanged path is a write every minute", w)
	}
	if got := readPageDaily(t, pd, site.ID, day); got["/still"] != [2]int{1, 1} || got["/growing"] != [2]int{2, 2} {
		t.Errorf("counts = %v, want /still [1 1] and /growing [2 2]", got)
	}
}
