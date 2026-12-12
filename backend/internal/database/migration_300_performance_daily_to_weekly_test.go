package database_test

// Migration 300 moves every performance check still run daily to weekly (monitoring on by default, ruling R4). This
// proves the file sets its lock_timeout before the UPDATE, moves daily rows (on or off) to weekly while keeping their
// next_check_at, leaves weekly and monthly rows alone, and changes nothing on a second run.

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

func TestMigration300MovesDailyPerformanceChecksToWeekly(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()

	b, err := os.ReadFile("../../migrations/300_performance_daily_to_weekly.sql")
	if err != nil {
		t.Fatal(err)
	}
	migration := string(b)
	const want = "SET LOCAL lock_timeout = '5s';"
	if strings.Count(migration, want) != 1 || strings.Index(migration, want) > strings.Index(migration, "UPDATE performance_config") {
		t.Fatalf("300: %q must appear once, before the UPDATE", want)
	}

	org := dbtesting.SeedOrg(t, c)
	dailyOn, dailyOff, weekly, monthly := dbtesting.SeedSite(t, c, org), dbtesting.SeedSite(t, c, org), dbtesting.SeedSite(t, c, org), dbtesting.SeedSite(t, c, org)
	next := time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)
	for _, r := range []struct {
		id        string
		enabled   bool
		frequency string
	}{{dailyOn.ID, true, "daily"}, {dailyOff.ID, false, "daily"}, {weekly.ID, true, "weekly"}, {monthly.ID, true, "monthly"}} {
		if _, err := c.DB().ExecContext(ctx,
			`INSERT INTO performance_config (site_id, enabled, frequency, next_check_at) VALUES ($1, $2, $3, $4)`,
			r.id, r.enabled, r.frequency, next); err != nil {
			t.Fatal(err)
		}
	}

	apply := func(run string) {
		t.Helper()
		tx, err := c.DB().BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, migration); err != nil {
			_ = tx.Rollback()
			t.Fatalf("%s run: %v", run, err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatalf("%s run: commit: %v", run, err)
		}
	}
	read := func(siteID string) (string, bool, time.Time) {
		t.Helper()
		var frequency string
		var enabled bool
		var at time.Time
		if err := c.DB().QueryRowContext(ctx,
			`SELECT frequency, enabled, next_check_at FROM performance_config WHERE site_id = $1`, siteID).Scan(&frequency, &enabled, &at); err != nil {
			t.Fatal(err)
		}
		return frequency, enabled, at
	}

	for _, run := range []string{"first", "second"} {
		apply(run)
		for _, w := range []struct {
			id        string
			frequency string
			enabled   bool
		}{{dailyOn.ID, "weekly", true}, {dailyOff.ID, "weekly", false}, {weekly.ID, "weekly", true}, {monthly.ID, "monthly", true}} {
			f, e, at := read(w.id)
			if f != w.frequency || e != w.enabled || !at.Equal(next) {
				t.Fatalf("%s run: site %s reads (%s, %v, %s), want (%s, %v, %s)", run, w.id, f, e, at, w.frequency, w.enabled, next)
			}
		}
	}
}
