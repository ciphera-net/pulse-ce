package database_test

// PULSE-284 / pulse-backend#992, PUL-17: CommitFlowDay / ReplaceFlowDay record a day complete only
// together with the store write of its rows, under the site's Journeys lock. (Migration 225's
// backfill tests re-ran its SQL over session_flows and went with that table, migration 235.) The forward aggregator's own resume behaviour is covered separately in
// internal/journeys (white-box, where processDay and buildJobsForSite live).

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// storedNowhere is a JourneyDayWrite that succeeds without storing anything: for tests about the
// completion record alone.
func storedNowhere(context.Context) error { return nil }

func journeyDayState(t *testing.T, c *database.Client, siteID string, day time.Time) (sessions int, ok bool) {
	t.Helper()
	err := c.DB().QueryRow(`SELECT sessions FROM journey_day_state WHERE site_id = $1 AND day = $2::date`,
		siteID, day.Format("2006-01-02")).Scan(&sessions)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, false
		}
		t.Fatalf("read journey_day_state: %v", err)
	}
	return sessions, true
}

func cleanupJourneyDayState(t *testing.T, c *database.Client, siteID string) {
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM journey_day_state WHERE site_id = $1`, siteID) })
}

// TestCommitFlowDayIsAllOrNothing: the store write runs inside the day's transaction, under the
// site's Journeys lock, BEFORE the completion row. A failed write records nothing — the day stays
// due — and the corrected retry completes it with its session count.
//
// MUTATION CHECKS: recording the completion row before calling write (or ignoring write's error)
// leaves a completion row after the failed write; running write outside the lock lets
// WithJourneysSiteLock take the lock while the write is in flight.
func TestCommitFlowDayIsAllOrNothing(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	cleanupJourneyDayState(t, c, site.ID)
	day := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)

	refused := errors.New("the store refused the day")
	if err := c.CommitFlowDay(ctx, site.ID, day, 700, func(context.Context) error { return refused }); !errors.Is(err, refused) {
		t.Fatalf("CommitFlowDay with a refused store write: err %v, want the write's error", err)
	}
	if _, ok := journeyDayState(t, c, site.ID, day); ok {
		t.Fatal("a day whose store write failed was recorded complete")
	}
	if last, err := c.GetLastCompletedFlowDate(ctx, site.ID); err != nil || !last.IsZero() {
		t.Fatalf("GetLastCompletedFlowDate after a failed commit = %v (%v), want zero", last, err)
	}

	// The retry: while its write runs, the site's Journeys lock is held — another writer (a reset,
	// the retention purge) cannot take it.
	var lockedOut error
	write := func(ctx context.Context) error {
		lockedOut = c.WithJourneysSiteLock(ctx, site.ID, 50*time.Millisecond, func(context.Context) error { return nil })
		return nil
	}
	if err := c.CommitFlowDay(ctx, site.ID, day, 700, write); err != nil {
		t.Fatalf("CommitFlowDay (retry): %v", err)
	}
	if !errors.Is(lockedOut, database.ErrJourneysSiteBusy) {
		t.Errorf("during the store write another writer took the site's Journeys lock (err %v), want ErrJourneysSiteBusy", lockedOut)
	}
	if n, ok := journeyDayState(t, c, site.ID, day); !ok || n != 700 {
		t.Errorf("journey_day_state after the retry = (%d, %v), want 700 sessions", n, ok)
	}
	if last, err := c.GetLastCompletedFlowDate(ctx, site.ID); err != nil || !last.Equal(day) {
		t.Errorf("GetLastCompletedFlowDate after the retry = %v (%v), want %v", last, err, day)
	}
}

// TestCommitFlowDayRefusesEmptyFlows pins CommitFlowDay's documented contract: the caller
// (journeys.processDay) must skip a zero-session day itself. Nothing is written or recorded.
func TestCommitFlowDayRefusesEmptyFlows(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	cleanupJourneyDayState(t, c, site.ID)
	day := time.Date(2026, 9, 2, 0, 0, 0, 0, time.UTC)

	wrote := false
	if err := c.CommitFlowDay(ctx, site.ID, day, 0, func(context.Context) error { wrote = true; return nil }); err == nil {
		t.Error("CommitFlowDay with no sessions: want an error, got nil")
	}
	if wrote {
		t.Error("CommitFlowDay with no sessions ran the store write")
	}
	if _, ok := journeyDayState(t, c, site.ID, day); ok {
		t.Error("CommitFlowDay with no sessions recorded the day complete")
	}
}

// TestCommitFlowDayRefusesToCompleteADayNothingStored: with no store write there is nowhere the
// day's rows would go, and a completion row would make the forward aggregator skip the day for
// good. Both day writers refuse, and record nothing.
func TestCommitFlowDayRefusesToCompleteADayNothingStored(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	cleanupJourneyDayState(t, c, site.ID)
	day := time.Date(2026, 9, 3, 0, 0, 0, 0, time.UTC)

	if err := c.CommitFlowDay(ctx, site.ID, day, 3, nil); !errors.Is(err, database.ErrJourneyDayNoWrite) {
		t.Errorf("CommitFlowDay with no write: err %v, want ErrJourneyDayNoWrite", err)
	}
	if err := c.ReplaceFlowDay(ctx, site.ID, day, 3, nil); !errors.Is(err, database.ErrJourneyDayNoWrite) {
		t.Errorf("ReplaceFlowDay with no write: err %v, want ErrJourneyDayNoWrite", err)
	}
	if _, ok := journeyDayState(t, c, site.ID, day); ok {
		t.Error("a day with no store write was recorded complete")
	}
}

// TestReplaceFlowDayKeepsTheCompletionInStepWithTheStore: a rebuilt day's completion row carries
// the new session count; a day rebuilt to nothing loses its row (it reads as never written, as the
// store's tombstone does); a refused write changes nothing.
func TestReplaceFlowDayKeepsTheCompletionInStepWithTheStore(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	cleanupJourneyDayState(t, c, site.ID)
	day := time.Date(2026, 9, 4, 0, 0, 0, 0, time.UTC)

	if err := c.CommitFlowDay(ctx, site.ID, day, 5, storedNowhere); err != nil {
		t.Fatal(err)
	}
	if err := c.ReplaceFlowDay(ctx, site.ID, day, 3, storedNowhere); err != nil {
		t.Fatal(err)
	}
	if n, ok := journeyDayState(t, c, site.ID, day); !ok || n != 3 {
		t.Fatalf("after a rebuild to 3 sessions: (%d, %v), want 3", n, ok)
	}
	if err := c.ReplaceFlowDay(ctx, site.ID, day, 0, func(context.Context) error { return errors.New("refused") }); err == nil {
		t.Fatal("ReplaceFlowDay with a refused write succeeded")
	}
	if n, ok := journeyDayState(t, c, site.ID, day); !ok || n != 3 {
		t.Fatalf("after a refused rebuild: (%d, %v), want the 3 sessions untouched", n, ok)
	}
	if err := c.ReplaceFlowDay(ctx, site.ID, day, 0, storedNowhere); err != nil {
		t.Fatal(err)
	}
	if _, ok := journeyDayState(t, c, site.ID, day); ok {
		t.Fatal("a day rebuilt to nothing kept its completion row")
	}
}
