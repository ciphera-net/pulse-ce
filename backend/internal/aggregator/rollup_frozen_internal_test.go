package aggregator

// Tests for the retention freeze in WriteKindRollupForDay (ErrRollupDayFrozen), round-3 pre-deploy
// review, 02-10-2026.

import (
	"context"
	"database/sql"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// recordingRollupKind registers, for the life of the test, a kind whose writer writes nothing and
// counts its calls: the freeze is decided before any kind's writer runs, so whether the writer ran
// at all is the whole observable (the dashboard kind these tests used, whose table showed it, went
// with dashboard_daily, PUL-17 Phase 2).
func recordingRollupKind(t *testing.T) (RollupKind, *atomic.Int32) {
	t.Helper()
	kind := RollupKind("frozen-test-kind")
	calls := &atomic.Int32{}
	RegisterRollupKind(kind, func(context.Context, *sql.Tx, string, time.Time, time.Time) error {
		calls.Add(1)
		return nil
	})
	t.Cleanup(func() {
		delete(rollupKindRegistry, kind)
		for i, k := range rollupKindOrder {
			if k == kind {
				rollupKindOrder = append(rollupKindOrder[:i], rollupKindOrder[i+1:]...)
				break
			}
		}
	})
	return kind, calls
}

// TestBackfillLeavesDaysBeforeTheRetentionCutoffUntouched is the review's reproduction, inverted. A
// day past a site's retention window has no raw events left, only the aggregates written while it
// had them. The backfill must leave those exactly as they are — the kind's writer must not run;
// before the freeze it overwrote the dashboard rollups with zeros (since retired; measured in
// production: one site's 15 already-purged days, 240 pageviews, shown as zero since 01-10-2026). A
// dirty mark on such a day is cleared, since nothing can recompute it, and computed_at stays.
func TestBackfillLeavesDaysBeforeTheRetentionCutoffUntouched(t *testing.T) {
	kind, calls := recordingRollupKind(t)
	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	ctx := context.Background()
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM rollup_state WHERE site_id = $1`, site.ID) })
	if _, err := c.DB().Exec(`UPDATE sites SET timezone = 'UTC' WHERE id = $1`, site.ID); err != nil {
		t.Fatalf("set timezone: %v", err)
	}
	dbtesting.SetSiteRetention(t, c, site.ID, 6)

	now := time.Now().UTC()
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, -8, 0)
	date := day.Format("2006-01-02")
	computed := now.Add(-200 * 24 * time.Hour).Truncate(time.Second)
	if _, err := c.DB().Exec(`INSERT INTO rollup_state (site_id, date, kind, computed_at, dirty_since) VALUES ($1, $2::date, $4, $3, now())`,
		site.ID, date, computed, string(kind)); err != nil {
		t.Fatalf("seed rollup_state: %v", err)
	}

	frozenBefore := testutil.ToFloat64(metrics.RollupDaysFrozen.WithLabelValues(string(kind), DayKindBackfill))
	written, err := WriteKindRollupRange(ctx, c, kind, site.ID, day, day)
	if err != nil {
		t.Fatalf("backfill over a frozen day: %v", err)
	}
	if written != 0 {
		t.Errorf("written = %d, want 0 for a day before the retention cutoff", written)
	}
	if n := calls.Load(); n != 0 {
		t.Errorf("the kind's writer ran %d time(s) for a frozen day, want 0", n)
	}
	if got := testutil.ToFloat64(metrics.RollupDaysFrozen.WithLabelValues(string(kind), DayKindBackfill)) - frozenBefore; got != 1 {
		t.Errorf("pulse_rollup_days_frozen_total{%s,backfill} rose by %v, want 1", kind, got)
	}

	var dirty *time.Time
	var computedAt time.Time
	if err := c.DB().QueryRow(`SELECT dirty_since, computed_at FROM rollup_state WHERE site_id = $1 AND date = $2::date AND kind = $3`,
		site.ID, date, string(kind)).Scan(&dirty, &computedAt); err != nil {
		t.Fatalf("read rollup_state: %v", err)
	}
	if dirty != nil {
		t.Errorf("dirty_since = %v on a frozen day; want it cleared so the writer stops retrying it", *dirty)
	}
	if !computedAt.Equal(computed) {
		t.Errorf("computed_at moved from %v to %v: a frozen day must not look freshly computed", computed, computedAt)
	}
}

// TestWriteKindRollupForDayReportsAFrozenDay: the per-day writer says why it wrote nothing, and a
// day starting exactly at the cutoff's day boundary or later is still written.
func TestWriteKindRollupForDayReportsAFrozenDay(t *testing.T) {
	kind, calls := recordingRollupKind(t)
	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	ctx := context.Background()
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM rollup_state WHERE site_id = $1`, site.ID) })
	if _, err := c.DB().Exec(`UPDATE sites SET timezone = 'UTC' WHERE id = $1`, site.ID); err != nil {
		t.Fatalf("set timezone: %v", err)
	}
	dbtesting.SetSiteRetention(t, c, site.ID, 6)

	cutoff := database.EventsRetentionCutoff(6, time.Now())
	frozenDay := time.Date(cutoff.Year(), cutoff.Month(), cutoff.Day(), 0, 0, 0, 0, time.UTC) // starts before the cutoff instant
	if _, err := WriteKindRollupForDay(ctx, c, kind, site.ID, frozenDay, frozenDay.AddDate(0, 0, 1), DayKindBackfill); !errors.Is(err, ErrRollupDayFrozen) {
		t.Fatalf("day containing the cutoff: err = %v, want ErrRollupDayFrozen", err)
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("the kind's writer ran for the frozen day (%d call(s))", n)
	}
	openDay := frozenDay.AddDate(0, 0, 1) // starts after the cutoff instant
	if _, err := WriteKindRollupForDay(ctx, c, kind, site.ID, openDay, openDay.AddDate(0, 0, 1), DayKindBackfill); err != nil {
		t.Fatalf("first day wholly inside retention: %v", err)
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("the kind's writer ran %d time(s) for the first day wholly inside retention, want 1", n)
	}
}

// TestRaisingRetentionDoesNotUnfreezeAPurgedDay is the third round-3 review's reproduction,
// inverted. A day purged under a 6-month retention stays frozen after the site's team moves to a plan
// keeping 24 months: its events are gone whatever the plan says now, and the purge recorded that
// (migration 217). Before the watermark the next dirty mark recomputed it from nothing: 500 -> 0.
func TestRaisingRetentionDoesNotUnfreezeAPurgedDay(t *testing.T) {
	kind, calls := recordingRollupKind(t)
	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	ctx := context.Background()
	t.Cleanup(func() {
		for _, table := range []string{"rollup_state", "site_retention_state"} {
			_, _ = c.DB().Exec(`DELETE FROM `+table+` WHERE site_id = $1`, site.ID)
		}
	})
	if _, err := c.DB().Exec(`UPDATE sites SET timezone = 'UTC' WHERE id = $1`, site.ID); err != nil {
		t.Fatalf("set timezone: %v", err)
	}
	dbtesting.SetSiteRetention(t, c, site.ID, 6)
	now := time.Now().UTC()
	// What the retention worker records before it deletes under the 6-month plan.
	if err := c.RecordEventsPurgedBefore(ctx, site.ID, database.EventsRetentionCutoff(6, now)); err != nil {
		t.Fatalf("record watermark: %v", err)
	}
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, -200)
	date := day.Format("2006-01-02")
	if _, err := c.DB().Exec(`INSERT INTO rollup_state (site_id, date, kind, computed_at) VALUES ($1, $2::date, $3, now() - interval '199 days')`, site.ID, date, string(kind)); err != nil {
		t.Fatalf("seed rollup_state: %v", err)
	}

	// The team upgrades to a plan keeping 24 months; then something marks the old day dirty.
	dbtesting.SetSiteRetention(t, c, site.ID, 24)
	if _, err := c.DB().Exec(`UPDATE rollup_state SET dirty_since = now() WHERE site_id = $1`, site.ID); err != nil {
		t.Fatalf("mark dirty: %v", err)
	}
	if _, err := WriteKindRollupForDay(ctx, c, kind, site.ID, day, day.AddDate(0, 0, 1), DayKindDirty); !errors.Is(err, ErrRollupDayFrozen) {
		t.Fatalf("err = %v after raising retention, want ErrRollupDayFrozen (the day's events were purged under the old plan)", err)
	}
	if n := calls.Load(); n != 0 {
		t.Errorf("the kind's writer ran %d time(s) after raising retention, want 0: it would recompute the day from nothing", n)
	}
}

// TestRollupWriterWarmsEveryFrozenDayCell: every (kind, day_kind) cell of
// pulse_rollup_days_frozen_total exists once the writer has started.
func TestRollupWriterWarmsEveryFrozenDayCell(t *testing.T) {
	warmRollupWriterMetrics()
	if got, want := testutil.CollectAndCount(metrics.RollupDaysFrozen), len(RegisteredRollupKinds())*4; got < want {
		t.Errorf("pulse_rollup_days_frozen_total has %d cells after warming, want at least %d (every kind x day kind)", got, want)
	}
}
