package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestCountVisiblePageviewsCountsOnlyVisiblePageviewsAndKeepsTheTimeoutLocal pins the drift check's
// Postgres side (08-10-2026): it counts exactly the product's visible pageviews in [start, end), and
// its batch-sized statement_timeout stays inside its own transaction — the pooled connection goes
// back with whatever timeout it had (the 15 s API default in production), on a ONE-connection pool
// so the probes before and after it run on that same backend.
//
// The timeout cannot leak by construction (the read-only transaction is always rolled back, which
// reverts any SET made in it); the probe pins that a later change keeps it inside the transaction.
// Mutation: dropping `event_name = 'pageview'` counts the custom event (count 3).
func TestCountVisiblePageviewsCountsOnlyVisiblePageviewsAndKeepsTheTimeoutLocal(t *testing.T) {
	c := dbtesting.OpenDB(t)
	c.DB().SetMaxOpenConns(1)
	c.DB().SetMaxIdleConns(1)
	c.DB().SetConnMaxLifetime(0)
	ctx := context.Background()
	if _, err := c.DB().ExecContext(ctx, `SELECT create_monthly_partition(0)`); err != nil {
		t.Fatalf("create_monthly_partition: %v", err)
	}
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	now := time.Now().UTC().Truncate(time.Second)
	start, end := now.Add(-time.Hour), now

	seedEventRow(t, c, site.ID, "dc-1", start)                    // counted (start is inclusive)
	seedEventRow(t, c, site.ID, "dc-2", now.Add(-30*time.Minute)) // counted
	seedEventRow(t, c, site.ID, "dc-3", end)                      // end is exclusive
	excluded := seedEventRow(t, c, site.ID, "dc-4", now.Add(-20*time.Minute))
	if _, err := c.DB().ExecContext(ctx, `UPDATE events SET excluded = true WHERE id = $1`, excluded); err != nil {
		t.Fatalf("exclude: %v", err)
	}
	custom := seedEventRow(t, c, site.ID, "dc-5", now.Add(-10*time.Minute))
	if _, err := c.DB().ExecContext(ctx, `UPDATE events SET event_name = 'signup' WHERE id = $1`, custom); err != nil {
		t.Fatalf("custom event: %v", err)
	}

	var before string
	if err := c.DB().QueryRowContext(ctx, `SHOW statement_timeout`).Scan(&before); err != nil {
		t.Fatalf("SHOW statement_timeout: %v", err)
	}

	n, err := c.CountVisiblePageviews(ctx, site.ID, start, end)
	if err != nil {
		t.Fatalf("CountVisiblePageviews: %v", err)
	}
	if n != 2 {
		t.Fatalf("count = %d, want 2 (two visible pageviews inside the window)", n)
	}

	var timeout string
	if err := c.DB().QueryRowContext(ctx, `SHOW statement_timeout`).Scan(&timeout); err != nil {
		t.Fatalf("SHOW statement_timeout: %v", err)
	}
	if timeout != before {
		t.Fatalf("statement_timeout after the count = %q, want the connection's own %q (the %s must stay LOCAL)",
			timeout, before, database.DriftCountStatementTimeout)
	}
}
