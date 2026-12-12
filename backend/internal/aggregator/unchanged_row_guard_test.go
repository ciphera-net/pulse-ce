package aggregator_test

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/aggregator"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// ══════════════════════════════════════════════════════════════════════════
// PULSE-182 integration — the UNCHANGED-ROW GUARD (step 4 of the integration
// mandate). Every rollup upsert (funnel_daily's; dashboard_daily's, dimension_daily's,
// dashboard_hourly's and visit_rollup's until they were retired) carries an
// `ON CONFLICT ... WHERE <written columns> IS DISTINCT FROM EXCLUDED.<same>`
// guard, exactly as pulse-backend#896 did for page_daily (internal/aggregator/
// pagedaily.go). These tests pin the property the guard exists for: a SECOND,
// IDENTICAL write must leave the row's xmin UNCHANGED (no tuple, no WAL — a
// read, not a write), while a write whose underlying data actually moved must
// still advance xmin (the guard must never swallow a real change).
// ══════════════════════════════════════════════════════════════════════════

// xminOf reads the system column xmin for exactly one row matched by whereSQL
// (a fragment like "site_id = $1 AND date = $2::date"), as text so it can be
// compared without caring about Postgres's internal xid type. Fails the test
// if the row is missing or ambiguous, since every caller here expects exactly
// one row to exist.
func xminOf(t *testing.T, c *database.Client, table, whereSQL string, args ...any) string {
	t.Helper()
	var xmin string
	row := c.DB().QueryRow(`SELECT xmin::text FROM `+table+` WHERE `+whereSQL, args...)
	if err := row.Scan(&xmin); err != nil {
		t.Fatalf("xminOf(%s, %s): %v", table, whereSQL, err)
	}
	return xmin
}

// TestUnchangedRowGuardFunnelDailySkipsTheRewriteAndStillPrunesShrunkSteps pins
// funnel_daily's unchanged-row guard, now on its only store (pulse.funnel_daily,
// here the in-memory store with the real writer's diff): an identical second
// write stores nothing, a step whose reached-count actually changes is the only
// one rewritten, and shrinking the funnel's step count still prunes (tombstones)
// the now-excess step_no.
func TestUnchangedRowGuardFunnelDailySkipsTheRewriteAndStillPrunesShrunkSteps(t *testing.T) {
	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	if _, err := c.DB().Exec(`SELECT create_monthly_partition($1)`, 0); err != nil {
		t.Fatalf("partition: %v", err)
	}
	ctx := context.Background()

	steps := []database.FunnelStep{
		{Order: 0, Name: "Home", Value: "/", Type: "exact"},
		{Order: 1, Name: "Pricing", Value: "/pricing", Type: "exact"},
	}
	funnel, err := c.CreateFunnel(dbtesting.FixtureCtx(ctx), site.ID, "guard-funnel", "", steps)
	if err != nil {
		t.Fatalf("create funnel: %v", err)
	}
	mem := dbtesting.UseMemFunnelDaily(t)
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM rollup_state WHERE site_id = $1`, site.ID)
	})

	day := time.Now().UTC().Truncate(24 * time.Hour).Add(-72 * time.Hour)
	dateStr := day.Format("2006-01-02")
	dayEnd := day.AddDate(0, 0, 1)

	seedRollupEvent(t, c, site.ID, rollupEvent{sessionID: "guard-f-a", path: "/", ts: day.Add(1 * time.Hour)})
	seedRollupEvent(t, c, site.ID, rollupEvent{sessionID: "guard-f-a", path: "/pricing", ts: day.Add(1*time.Hour + 5*time.Minute)})

	write := func(stage string) database.FunnelDailyCHWrite {
		t.Helper()
		if _, err := aggregator.WriteKindRollupForDay(ctx, c, aggregator.RollupKindFunnels, site.ID, day, dayEnd, aggregator.DayKindBackfill); err != nil {
			t.Fatalf("WriteKindRollupForDay (funnels, %s): %v", stage, err)
		}
		w, ok := mem.LastWrite(site.ID, dateStr)
		if !ok {
			t.Fatalf("%s: the funnels writer stored nothing for %s", stage, dateStr)
		}
		return w.FunnelDailyCHWrite
	}

	if w := write("first"); w.Upserted != 2 || w.Tombstoned != 0 {
		t.Fatalf("first write stored %+v, want both steps", w)
	}

	// Second write, nothing changed — nothing is stored.
	if w := write("second, identical"); w.Upserted != 0 || w.Tombstoned != 0 {
		t.Errorf("funnel_daily: an identical second write stored %+v, want nothing", w)
	}

	// A real change: a second session reaches step 1 only — step 1's reached
	// count moves, step 2's does not, so ONLY step 1 is rewritten.
	seedRollupEvent(t, c, site.ID, rollupEvent{sessionID: "guard-f-b", path: "/", ts: day.Add(2 * time.Hour)})
	if w := write("third, changed"); w.Upserted != 1 || w.Tombstoned != 0 {
		t.Errorf("funnel_daily: a change to step 1 alone stored %+v, want step 1 only", w)
	}
	if got := mem.Funnel(site.ID, funnel.ID, dateStr); got[1].Reached != 2 || got[2].Reached != 1 {
		t.Errorf("funnel_daily after the change: %+v, want step 1 reached 2 and step 2 reached 1", got)
	}

	// Shrink the funnel to ONE step and rewrite — step_no=2 must be PRUNED
	// even though the guard governs every write.
	if _, err := c.UpdateFunnel(ctx, funnel.ID, site.ID, "guard-funnel", "", steps[:1]); err != nil {
		t.Fatalf("shrink funnel: %v", err)
	}
	if w := write("fourth, shrunk"); w.Tombstoned != 1 {
		t.Errorf("funnel_daily: shrinking to 1 step tombstoned %d steps, want 1", w.Tombstoned)
	}
	if got := mem.Funnel(site.ID, funnel.ID, dateStr); len(got) != 1 {
		t.Errorf("funnel_daily step_no=2 survived shrinking the funnel to 1 step (prune did not run after the guard change): %+v", got)
	}
}
