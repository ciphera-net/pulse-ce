package aggregator_test

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/aggregator"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestLegacyStateStampsTheReadStartNotTheEnd pins what legacy_aggregator_state.computed_at
// records: the database clock at the START of aggregateSite's write (inside the page_daily
// transaction, before the first events read), never a NOW() taken after the pipeline finishes.
//
// Why it matters: legacyAggregatorDuePolicy treats a heal day as incorporating a conviction once
// computed_at is past that conviction's decided_at plus legacyHealCommitMargin. If computed_at
// were the END of the pipeline, a conviction that committed while the pipeline was running (after
// its reads, so the write did not see it) could still be stamped as incorporated whenever the
// pipeline outlasted the margin, and the day would never be re-healed for it. The hook stretches
// the write between its clock read and its events read; the stamp must land before that pause,
// not after it.
func TestLegacyStateStampsTheReadStartNotTheEnd(t *testing.T) {
	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	ensurePartitions(t, c)

	agg := aggregator.NewAggregator(c, time.Hour)
	ctx := context.Background()
	day := time.Now().UTC().AddDate(0, 0, -20).Truncate(24 * time.Hour)
	seedPageview(t, c, site.ID, day.Add(10*time.Hour), false)
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM legacy_aggregator_state WHERE site_id = $1`, site.ID)
	})

	const pause = 1500 * time.Millisecond
	var resumedAt time.Time
	aggregator.SetAfterReadStartHookForTest(agg, func() {
		time.Sleep(pause)
		if err := c.DB().QueryRow(`SELECT now()`).Scan(&resumedAt); err != nil {
			t.Errorf("read the database clock after the pause: %v", err)
		}
	})

	if _, err := agg.RecomputeRange(ctx, site.ID, day, day); err != nil {
		t.Fatalf("RecomputeRange: %v", err)
	}
	if resumedAt.IsZero() {
		t.Fatal("the hook never ran: aggregatePageDaily did not reach the point after its clock read")
	}

	var computedAt time.Time
	if err := c.DB().QueryRow(
		`SELECT computed_at FROM legacy_aggregator_state WHERE site_id = $1 AND date = $2::date`,
		site.ID, day.Format("2006-01-02")).Scan(&computedAt); err != nil {
		t.Fatalf("read legacy_aggregator_state: %v", err)
	}

	// The stamp must precede the pause by (almost) the whole pause: it was taken before the
	// events read, and the pause ran before that read.
	if lead := resumedAt.Sub(computedAt); lead < pause-200*time.Millisecond {
		t.Fatalf("computed_at %s is only %s before the post-pause clock %s; want at least %s: "+
			"the state was stamped after the pipeline, not at its read start",
			computedAt.Format(time.RFC3339Nano), lead, resumedAt.Format(time.RFC3339Nano), pause-200*time.Millisecond)
	}
}
