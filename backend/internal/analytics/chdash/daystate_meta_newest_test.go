package chdash

import (
	"context"
	"os"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
)

// TestDayStateMetaNewestGenerationWinsAcrossTiers (PULSE-296): a day can have a ds_meta row in
// BOTH tiers — a settling day rebuilt after the settling horizon lands in the settled tier while
// its older settling row waits for the collector. The read path must pin the NEWEST generation,
// whichever tier holds it, and return ONE row for the day. Mutation check: removing
// `LIMIT 1 BY day` returns two rows for the day.
func TestDayStateMetaNewestGenerationWinsAcrossTiers(t *testing.T) {
	addr := os.Getenv("TEST_CLICKHOUSE_ADDR")
	if addr == "" {
		t.Skip("TEST_CLICKHOUSE_ADDR not set; skipping ClickHouse day-state meta test")
	}
	ctx := context.Background()
	c := Open(Config{
		Addr: []string{addr}, Database: "pulse",
		Username: os.Getenv("CLICKHOUSE_USERNAME"), Password: os.Getenv("CLICKHOUSE_PASSWORD"),
		MaxOpenConns: 2, MaxIdleConns: 2, ConnMaxLifetime: time.Minute, DialTimeout: 5 * time.Second,
	})
	t.Cleanup(func() { _ = c.Close() })
	if err := daystate.ApplySchema(ctx, c.db); err != nil {
		t.Fatalf("ApplySchema: %v", err)
	}

	insert := func(tier daystate.Tier, siteID, day string, generation uint64) {
		t.Helper()
		_, err := c.db.ExecContext(ctx, `
			INSERT INTO `+daystate.TableName("ds_meta", tier)+` (site_id, day, generation, built_lsn, built_commit_time, tz, def_hash, crossing_prev, crossing_next, row_count, built_at)
			VALUES ({site_id:UUID}, {day:Date}, {generation:UInt64}, 1, now64(6), 'UTC', 'h', 0, 0, 0, now64(6))`,
			chdriver.Named("site_id", siteID), chdriver.Named("day", day), chdriver.Named("generation", generation))
		if err != nil {
			t.Fatalf("insert meta (%s): %v", tier, err)
		}
	}
	day := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		name                     string
		settled, settling, want uint64
	}{
		{"settled newer (rebuilt after the horizon)", 7, 4, 7},
		{"settling newer", 3, 9, 9},
	} {
		t.Run(tc.name, func(t *testing.T) {
			siteID := uuid.New().String()
			insert(daystate.Settled, siteID, day.Format("2006-01-02"), tc.settled)
			insert(daystate.Settling, siteID, day.Format("2006-01-02"), tc.settling)
			metas, err := c.DayStateMeta(ctx, siteID, []time.Time{day}, "UTC")
			if err != nil {
				t.Fatalf("DayStateMeta: %v", err)
			}
			if len(metas) != 1 {
				t.Fatalf("DayStateMeta returned %d rows for one day, want 1", len(metas))
			}
			if metas[0].Generation != tc.want {
				t.Fatalf("pinned generation = %d, want %d (the newest across both tiers)", metas[0].Generation, tc.want)
			}
		})
	}
}
