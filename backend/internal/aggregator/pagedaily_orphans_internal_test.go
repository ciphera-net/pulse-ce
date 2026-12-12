package aggregator

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// sweepRecordingWriter is a ClickHouse page_daily writer whose table holds a fixed set of sites:
// it records every DeleteSite and Sites call, can fail its next Sites call like an unreachable
// server, and accepts every day write (the cycle writes other sites of the shared test database).
type sweepRecordingWriter struct {
	mu        sync.Mutex
	sites     []string
	failSites bool
	listed    int
	deleted   []string
}

func (w *sweepRecordingWriter) WriteDay(context.Context, string, time.Time, uint64, []database.PageDailyRow) (database.PageDailyCHWrite, error) {
	return database.PageDailyCHWrite{}, nil
}

func (w *sweepRecordingWriter) DeleteSite(_ context.Context, siteID string) (int64, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.deleted = append(w.deleted, siteID)
	return 1, nil
}

func (w *sweepRecordingWriter) Sites(context.Context) ([]string, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.listed++
	if w.failSites {
		w.failSites = false
		return nil, errors.New("dial tcp: connection refused")
	}
	return slices.Clone(w.sites), nil
}

func (w *sweepRecordingWriter) snapshot() (listed int, deleted []string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.listed, slices.Clone(w.deleted)
}

// TestPageDailyCHOrphanSweepRunsInTheCycle (PUL-17 Phase 2) drives the aggregator's REAL cycle:
// the ClickHouse page_daily orphan sweep runs at the end of it, removes exactly the site Postgres
// no longer has (never a live site, never a soft-deleted one that can still be restored), runs again
// on the very next cycle after a failure, and otherwise at most hourly.
//
// MUTATION CHECKS: record the gate's success even when the sweep fails → the cycle after the
// failure does not sweep and the orphan is never deleted here; drop the sweep call from
// aggregateAt → nothing is listed or deleted; filter existingSiteIDs on `deleted_at IS NULL` → the
// soft-deleted site is deleted too.
func TestPageDailyCHOrphanSweepRunsInTheCycle(t *testing.T) {
	c := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, c)
	live := dbtesting.SeedSite(t, c, org)
	soft := dbtesting.SeedSite(t, c, org)
	if _, err := c.DB().Exec(`UPDATE sites SET deleted_at = NOW() WHERE id = $1`, soft.ID); err != nil {
		t.Fatalf("soft-delete: %v", err)
	}
	orphan := uuid.New().String() // a site Postgres no longer has
	ensureLegacyAggregatorPartitions(t, c)

	w := &sweepRecordingWriter{sites: []string{live.ID, soft.ID, orphan}, failSites: true}
	database.SetPageDailyCHWriter(w)
	t.Cleanup(func() { database.SetPageDailyCHWriter(nil) })
	agg := NewAggregator(c, time.Hour)
	now := time.Now().UTC()

	// 1. ClickHouse down: the pass fails, is counted, deletes nothing.
	failBefore := testutil.ToFloat64(metrics.PageDailyCHWriteFailures)
	agg.RunOnceAt(context.Background(), now)
	if listed, deleted := w.snapshot(); listed != 1 || len(deleted) != 0 {
		t.Fatalf("cycle 1 (ClickHouse down): listed %d, deleted %v; want one attempt and no deletion", listed, deleted)
	}
	if d := testutil.ToFloat64(metrics.PageDailyCHWriteFailures) - failBefore; d != 1 {
		t.Fatalf("a failed sweep moved pulse_page_daily_ch_write_failures_total by %v, want 1", d)
	}

	// 2. The very next cycle sweeps again and removes the orphan, and only the orphan.
	delBefore := testutil.ToFloat64(metrics.PageDailyCHOrphansDeleted)
	agg.RunOnceAt(context.Background(), now.Add(time.Minute))
	listed, deleted := w.snapshot()
	if listed != 2 {
		t.Fatalf("cycle 2: listed %d times in total, want 2 — a failure must not hold the sweep for an hour", listed)
	}
	if !slices.Equal(deleted, []string{orphan}) {
		t.Fatalf("cycle 2 deleted %v, want exactly the orphan %s (never the live site, never the soft-deleted one)", deleted, orphan)
	}
	if d := testutil.ToFloat64(metrics.PageDailyCHOrphansDeleted) - delBefore; d != 1 {
		t.Fatalf("pulse_page_daily_ch_orphans_deleted_total moved by %v, want 1", d)
	}

	// 3. After a success it holds for the interval, then runs again.
	agg.RunOnceAt(context.Background(), now.Add(2*time.Minute))
	if listed, _ := w.snapshot(); listed != 2 {
		t.Fatalf("cycle 3 (within the hour): listed %d in total, want still 2", listed)
	}
	agg.RunOnceAt(context.Background(), now.Add(time.Minute+pageDailyOrphanSweepInterval))
	if listed, _ := w.snapshot(); listed != 3 {
		t.Fatalf("cycle 4 (an hour after the success): listed %d in total, want 3", listed)
	}
}
