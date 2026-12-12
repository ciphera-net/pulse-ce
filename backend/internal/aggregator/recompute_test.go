package aggregator_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/aggregator"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

func ensurePartitions(t *testing.T, c *database.Client) {
	t.Helper()
	for _, monthsAhead := range []int{-2, -1, 0} {
		if _, err := c.DB().Exec(`SELECT create_monthly_partition($1)`, monthsAhead); err != nil {
			t.Fatalf("create events partition (months_ahead=%d): %v", monthsAhead, err)
		}
	}
}

func seedPageview(t *testing.T, c *database.Client, siteID string, ts time.Time, excluded bool) {
	t.Helper()
	id := uuid.New().String()
	_, err := c.DB().Exec(`
		INSERT INTO events (id, site_id, session_id, event_name, path, device_type, browser, timestamp, excluded)
		VALUES ($1, $2, $3, 'pageview', '/', 'desktop', 'Firefox', $4, $5)`,
		id, siteID, uuid.New().String(), ts, excluded,
	)
	if err != nil {
		t.Fatalf("seed pageview: %v", err)
	}
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM events WHERE id = $1`, id) })
}

// The scheduled aggregator only ever writes yesterday and today, so every older
// daily_stats row is frozen at the moment it was written and nothing reconciles it
// against `events` afterwards. That is what made the 07-08-2026 production drift
// permanent: 45 mismatching site-days on ciphera.net, none of which could self-heal.
//
// PreviewRange is the read-only half of the remedy and has to be trustworthy on its
// own, because it is what an operator reads before deciding whether to rewrite
// historical numbers customers may already have exported.
//
// MUTATION CHECK: drop `AND excluded = false` from PreviewRange's count and the
// excluded-event subtest reports a discrepancy where there is none.
func TestPreviewRangeDetectsAndIgnoresExcluded(t *testing.T) {
	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	ensurePartitions(t, c)
	dbtesting.UseMemPageDaily(t)

	agg := aggregator.NewAggregator(c, time.Hour)
	ctx := context.Background()

	// A day far enough back that the scheduled cycle would never touch it.
	day := time.Now().UTC().AddDate(0, 0, -10).Truncate(24 * time.Hour)
	noon := day.Add(12 * time.Hour)

	t.Run("missing row with real traffic is reported", func(t *testing.T) {
		for i := 0; i < 4; i++ {
			seedPageview(t, c, site.ID, noon, false)
		}

		diffs, err := agg.PreviewRange(ctx, site.ID, day, day)
		if err != nil {
			t.Fatalf("PreviewRange: %v", err)
		}
		if len(diffs) != 1 {
			t.Fatalf("got %d diffs, want 1 — a day with traffic and no page_daily row is a discrepancy", len(diffs))
		}
		if diffs[0].Live != 4 || diffs[0].Stored != -1 {
			t.Errorf("got stored=%d live=%d, want stored=-1 live=4", diffs[0].Stored, diffs[0].Live)
		}
	})

	t.Run("recompute makes it agree", func(t *testing.T) {
		written, err := agg.RecomputeRange(ctx, site.ID, day, day)
		if err != nil {
			t.Fatalf("RecomputeRange: %v", err)
		}
		if written != 1 {
			t.Fatalf("recomputed %d site-days, want 1", written)
		}

		diffs, err := agg.PreviewRange(ctx, site.ID, day, day)
		if err != nil {
			t.Fatalf("PreviewRange after recompute: %v", err)
		}
		if len(diffs) != 0 {
			t.Fatalf("got %d diffs after recompute, want 0 — recompute must leave the range reconciled: %+v", len(diffs), diffs)
		}
	})

	t.Run("excluded traffic does not create a phantom discrepancy", func(t *testing.T) {
		// Row already agrees at 4. Adding excluded traffic must not change that:
		// excluded events are hidden from every read path, so neither the stored
		// aggregate nor the live count may move.
		for i := 0; i < 3; i++ {
			seedPageview(t, c, site.ID, noon, true)
		}

		diffs, err := agg.PreviewRange(ctx, site.ID, day, day)
		if err != nil {
			t.Fatalf("PreviewRange: %v", err)
		}
		if len(diffs) != 0 {
			t.Fatalf("got %d diffs, want 0 — excluded events must not count: %+v", len(diffs), diffs)
		}
	})
}

// A daily_stats row must keep healing for longer than the delayed quarantine
// evaluator can reach back.
//
// Events leave `events` AFTER their day is aggregated: measured on production
// 07-08-2026, 1,063 of 9,503 quarantined events were moved out up to 23h33m after
// creation (detection_method='delayed'). With a yesterday+today window, a day
// finalised before that evaluator ran was never rewritten again and stayed wrong
// forever — which is how 4 site-days ended up recording events that no longer
// exist.
//
// MUTATION CHECK: set recomputeDays back to 2 and the day-before-yesterday case
// fails, because that day falls outside the window and is never rewritten.
//
// PR-3 (L4): each subtest now seeds its OWN site, rather than sharing one across all three
// days. Before PR-3's closed-day throttle existed, re-running RunOnce on the SAME site across
// subtests was harmless, because every cycle rewrote every rolling-window day unconditionally.
// Now the "today" subtest's single RunOnce call ALSO writes legacy_aggregator_state for
// yesterday and the day before (buildJobs enqueues all three every cycle, regardless of which
// one the test is about) — so a shared site would have the "yesterday" subtest's own freshly
// seeded stale row throttled by a computed_at the PRIOR subtest just wrote, moments earlier,
// for the same site-day. A fresh site per subtest keeps every (site, date) pair never-written
// (always due) on its own first RunOnce call, which is what this test is actually about: the
// WIDTH of the rolling window, not same-process re-entry timing.
func TestCycleRewritesDayBeforeYesterday(t *testing.T) {
	c := dbtesting.OpenDB(t)
	pd := dbtesting.UseMemPageDaily(t)
	org := dbtesting.SeedOrg(t, c)
	ensurePartitions(t, c)

	agg := aggregator.NewAggregator(c, time.Hour)
	ctx := context.Background()
	today := time.Now().UTC().Truncate(24 * time.Hour)

	for _, tc := range []struct {
		name     string
		daysBack int
		wantHeal bool
	}{
		{"today", 0, true},
		{"yesterday", 1, true},
		{"the day before yesterday", 2, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			site := dbtesting.SeedSite(t, c, org)
			day := today.AddDate(0, 0, -tc.daysBack)
			// Seed real traffic at midday so it cannot straddle a boundary.
			for i := 0; i < 3; i++ {
				seedPageview(t, c, site.ID, day.Add(12*time.Hour), false)
			}
			// A stale row, as if events were removed after it was written.
			freezePageDaily(t, pd, site.ID, day.Format("2006-01-02"), 99)
			t.Cleanup(func() {
				_, _ = c.DB().Exec(`DELETE FROM legacy_aggregator_state WHERE site_id=$1`, site.ID)
			})

			agg.RunOnce(ctx)

			got := storedPageviews(t, pd, site.ID, day.Format("2006-01-02"))
			if tc.wantHeal && got != 3 {
				t.Errorf("stored pageviews = %d, want 3 — the cycle did not rewrite %s, so a row invalidated after it was written stays wrong forever", got, tc.name)
			}
		})
	}
}

// TestPreviewRangeRefusesWithoutTheStoredSide pins that the drift check fails rather than
// comparing against nothing when no ClickHouse read of page_daily is installed: page_daily is a
// ClickHouse table only, so a "no row" answer there would report every day with traffic as drift
// (or, inverted, none) — a check that is red or green about itself rather than about the data.
//
// MUTATION CHECK: make database.PageDailyStoredPageviews answer (0, false, nil) without an arm and
// this reports a diff instead of an error.
func TestPreviewRangeRefusesWithoutTheStoredSide(t *testing.T) {
	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	ensurePartitions(t, c)
	database.SetPageDailyStoredCHArm(nil)

	day := time.Now().UTC().AddDate(0, 0, -10).Truncate(24 * time.Hour)
	seedPageview(t, c, site.ID, day.Add(12*time.Hour), false)

	diffs, err := aggregator.NewAggregator(c, time.Hour).PreviewRange(context.Background(), site.ID, day, day)
	if !errors.Is(err, database.ErrPageDailyStoredUnconfigured) {
		t.Fatalf("PreviewRange = %+v, %v; want database.ErrPageDailyStoredUnconfigured", diffs, err)
	}
}
