package database_test

// EventDeletionStats feeds the pulse_event_deletions_* gauges (internal/retention). Counts are compared
// against a reading taken first, with >=, because CI's database is shared with every other test whose
// site cleanup leaves a record behind.

import (
	"context"
	"errors"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

func eventDeletionStatFor(t *testing.T, c *database.Client, reason string) database.EventDeletionStat {
	t.Helper()
	stats, err := c.EventDeletionStats(context.Background())
	if err != nil {
		t.Fatalf("EventDeletionStats: %v", err)
	}
	for _, s := range stats {
		if s.Reason == reason {
			return s
		}
	}
	return database.EventDeletionStat{Reason: reason}
}

func TestEventDeletionStatsReportsOpenFailingAndOldest(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	cleanupDeletions(t, c, site.ID)

	before := eventDeletionStatFor(t, c, "site_deleted")
	if err := c.DeleteSite(ctx, site.ID); err != nil {
		t.Fatalf("DeleteSite: %v", err)
	}
	// The trigger stamped it now(); put its request two hours back so the age is unmistakable.
	if _, err := c.DB().Exec(`UPDATE event_deletions SET recorded_at = now() - interval '2 hours' WHERE site_id = $1 AND completed_at IS NULL`, site.ID); err != nil {
		t.Fatal(err)
	}

	got := eventDeletionStatFor(t, c, "site_deleted")
	if got.Open < before.Open+1 {
		t.Errorf("open = %d, want at least %d", got.Open, before.Open+1)
	}
	if got.OldestOpenSeconds < 7200 {
		t.Errorf("oldest open = %.0f s, want at least 7200 (the record was back-dated two hours, on the database clock)", got.OldestOpenSeconds)
	}
	if got.Failing != before.Failing {
		t.Errorf("failing = %d with no failed attempt, want %d", got.Failing, before.Failing)
	}

	var id int64
	if err := c.DB().QueryRow(`SELECT id FROM event_deletions WHERE site_id = $1 AND completed_at IS NULL`, site.ID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := c.FailEventDeletion(ctx, id, errors.New("clickhouse refused the delete")); err != nil {
			t.Fatal(err)
		}
	}
	failed := eventDeletionStatFor(t, c, "site_deleted")
	if failed.Failing < before.Failing+1 {
		t.Errorf("failing = %d after two failed attempts, want at least %d", failed.Failing, before.Failing+1)
	}
	if failed.MaxAttempts < 2 {
		t.Errorf("max attempts = %d after two failed attempts, want at least 2", failed.MaxAttempts)
	}

	// Completion takes the row out of every figure: it is read back by its own id, since the shared
	// table may hold other tests' open rows.
	if err := c.CompleteEventDeletion(ctx, id, 0); err != nil {
		t.Fatal(err)
	}
	var open bool
	var lastError *string
	if err := c.DB().QueryRow(`SELECT completed_at IS NULL, last_error FROM event_deletions WHERE id = $1`, id).Scan(&open, &lastError); err != nil {
		t.Fatal(err)
	}
	if open || lastError != nil {
		t.Fatalf("after completion open = %v, last_error = %v; want closed with no error", open, lastError)
	}
	done := eventDeletionStatFor(t, c, "site_deleted")
	if done.Open != before.Open || done.Failing != before.Failing {
		t.Errorf("after completion open/failing = %d/%d, want the readings from before the deletion, %d/%d (a completed row must not count)",
			done.Open, done.Failing, before.Open, before.Failing)
	}
}
