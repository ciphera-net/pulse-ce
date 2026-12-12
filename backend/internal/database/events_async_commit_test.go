package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// 04-10-2026 disk-saturation audit, L9/D5 (approved):
// an internal note §5/§6.
//
// UpdateEventMetrics now commits its beacon UPDATE with `SET LOCAL
// synchronous_commit = off`, inside its own short transaction, instead of a
// single autocommit statement that waits for its own WAL flush. The two
// properties that matter are both pinned here against real SQL: the setting
// cannot leak past this call onto the pooled connection's NEXT caller (LOCAL
// scope, reverted at COMMIT), and the GREATEST/COALESCE column semantics —
// including the quarantined_events fallback — are byte-for-byte what they
// were before this change.

func seedEventRow(t *testing.T, c *database.Client, siteID, sessionID string, at time.Time) string {
	t.Helper()
	id := uuid.New().String()
	if _, err := c.DB().Exec(`
		INSERT INTO events (id, site_id, session_id, event_name, path, device_type, timestamp)
		VALUES ($1, $2, $3, 'pageview', '/', 'desktop', $4)`,
		id, siteID, sessionID, at); err != nil {
		t.Fatalf("seed event row: %v", err)
	}
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM events WHERE id = $1`, id) })
	return id
}

// TestUpdateEventMetricsSynchronousCommitDoesNotLeakToTheNextCaller is the
// load-bearing test for L9/D5. It forces the test client onto a ONE-connection
// pool, so the UpdateEventMetrics call and the probe immediately after it are
// guaranteed to run on the same physical backend — the exact condition under
// which a leaked session-level setting would be visible to "whoever borrows
// this connection next".
//
// MUTATION CHECK: change `SET LOCAL synchronous_commit = off` in
// UpdateEventMetrics to `SET synchronous_commit = off` (drop LOCAL). A plain
// SET inside a transaction block keeps its new value after COMMIT — only
// ROLLBACK would revert it — so the probe below reads back "off" instead of
// "on" and this test fails. Restored after confirming the failure.
func TestUpdateEventMetricsSynchronousCommitDoesNotLeakToTheNextCaller(t *testing.T) {
	c := dbtesting.OpenDB(t)

	// One connection only, kept alive in the pool, so the UPDATE's transaction
	// and the SHOW probe after it cannot land on two different backends.
	c.DB().SetMaxOpenConns(1)
	c.DB().SetMaxIdleConns(1)
	c.DB().SetConnMaxLifetime(0)

	ctx := context.Background()
	if _, err := c.DB().ExecContext(ctx, `SELECT create_monthly_partition(0)`); err != nil {
		t.Fatalf("create_monthly_partition: %v", err)
	}

	org := dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, org)
	id := seedEventRow(t, c, site.ID, "d5-leak-probe", time.Now().UTC())

	dur, vis, scroll, eng := 12.5, 9.0, 40, 7.0
	if err := c.UpdateEventMetrics(ctx, id, dur, &vis, &scroll, &eng); err != nil {
		t.Fatalf("UpdateEventMetrics: %v", err)
	}

	// Sanity: the connection really was reused for both — Go's pool would
	// otherwise mask a leak by handing the probe a fresh, untouched backend.
	if open := c.DB().Stats().OpenConnections; open != 1 {
		t.Fatalf("pool opened %d connections, want exactly 1 — the leak probe below would be meaningless", open)
	}

	var syncCommit string
	if err := c.DB().QueryRowContext(ctx, "SHOW synchronous_commit").Scan(&syncCommit); err != nil {
		t.Fatalf("SHOW synchronous_commit: %v", err)
	}
	if syncCommit != "on" {
		t.Fatalf("synchronous_commit = %q after UpdateEventMetrics, want %q — SET LOCAL leaked past COMMIT onto the pooled connection", syncCommit, "on")
	}
}

// TestUpdateEventMetricsKeepsGreatestSemanticsUnderAsyncCommit pins the exact
// column arithmetic the async-commit rewrite was required to leave untouched:
// GREATEST/COALESCE monotonic merge, and NULL-stays-NULL for an omitted
// measure. Same assertions the synchronous version always had to satisfy —
// re-pinned here against the transaction-wrapped form.
func TestUpdateEventMetricsKeepsGreatestSemanticsUnderAsyncCommit(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	if _, err := c.DB().ExecContext(ctx, `SELECT create_monthly_partition(0)`); err != nil {
		t.Fatalf("create_monthly_partition: %v", err)
	}

	org := dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, org)
	id := seedEventRow(t, c, site.ID, "d5-greatest", time.Now().UTC())

	// First beacon: duration 10, visible 5, scroll 50, engaged 4.
	d1, v1, s1, e1 := 10.0, 5.0, 50, 4.0
	if err := c.UpdateEventMetrics(ctx, id, d1, &v1, &s1, &e1); err != nil {
		t.Fatalf("first UpdateEventMetrics: %v", err)
	}

	// A late, SMALLER beacon must not roll any column backwards, and omitting
	// engaged_duration must leave it exactly where it was (never zeroed).
	d2, v2, s2 := 3.0, 2.0, 10
	if err := c.UpdateEventMetrics(ctx, id, d2, &v2, &s2, nil); err != nil {
		t.Fatalf("second UpdateEventMetrics: %v", err)
	}

	var duration, visible float64
	var scroll int
	var engaged *float64
	err := c.DB().QueryRowContext(ctx, `SELECT duration, visible_duration, scroll_depth, engaged_duration FROM events WHERE id = $1`, id).
		Scan(&duration, &visible, &scroll, &engaged)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if duration != d1 {
		t.Errorf("duration = %v, want %v (GREATEST must keep the larger first beacon)", duration, d1)
	}
	if visible != v1 {
		t.Errorf("visible_duration = %v, want %v", visible, v1)
	}
	if scroll != s1 {
		t.Errorf("scroll_depth = %v, want %v", scroll, s1)
	}
	if engaged == nil || *engaged != e1 {
		t.Errorf("engaged_duration = %v, want %v (a beacon that omits it must not zero it)", engaged, e1)
	}
}

// TestUpdateEventMetricsFallsBackToQuarantinedInOneTransaction pins the
// structural change this rewrite made explicit: the primary UPDATE (events)
// and the fallback UPDATE (quarantined_events) now share ONE transaction and
// ONE SET LOCAL, rather than each being its own autocommit statement. The
// observable contract is unchanged — a row absent from `events` still gets
// its metrics merged into `quarantined_events` with the same GREATEST rules —
// which this pins directly.
func TestUpdateEventMetricsFallsBackToQuarantinedInOneTransaction(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()

	org := dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, org)

	id := uuid.New().String()
	if _, err := c.DB().ExecContext(ctx, `
		INSERT INTO quarantined_events (id, site_id, session_id, event_name, path,
			timestamp, quarantined_at, detection_reason, detection_method, confidence_score, detection_metadata,
			duration, visible_duration, scroll_depth)
		VALUES ($1,$2,'d5-quarantine-fallback','pageview','/',NOW(),NOW(),'bot_ua','instant',0.9,'{}'::jsonb,2,1,10)`,
		id, site.ID); err != nil {
		t.Fatalf("seed quarantined row: %v", err)
	}
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM quarantined_events WHERE id = $1`, id) })

	dur, vis, scroll, eng := 20.0, 15.0, 80, 6.0
	if err := c.UpdateEventMetrics(ctx, id, dur, &vis, &scroll, &eng); err != nil {
		t.Fatalf("UpdateEventMetrics (quarantine fallback): %v", err)
	}

	var duration, visible float64
	var scrollDepth int
	var engaged *float64
	err := c.DB().QueryRowContext(ctx, `SELECT duration, visible_duration, scroll_depth, engaged_duration FROM quarantined_events WHERE id = $1`, id).
		Scan(&duration, &visible, &scrollDepth, &engaged)
	if err != nil {
		t.Fatalf("read back quarantined_events: %v", err)
	}
	if duration != dur || visible != vis || scrollDepth != scroll {
		t.Errorf("quarantined_events got (%v,%v,%v), want (%v,%v,%v)", duration, visible, scrollDepth, dur, vis, scroll)
	}
	if engaged == nil || *engaged != eng {
		t.Errorf("quarantined_events engaged_duration = %v, want %v", engaged, eng)
	}
}
