package chwriter

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
)

// TestWriteDayUnderTheAggregatorsDeadline writes and deletes a day the way production does: as the
// writer identity with its production profile (max_execution_time MAX 180; cdc-test creates it), from
// a context carrying the legacy aggregator's 5-minute worker deadline. clickhouse-go sends that
// deadline as max_execution_time = remaining + 5 s, so without chdeadline.Within every statement was
// refused before it ran — production 10-10-2026, the moment the writer was switched on.
//
// Env: TEST_CLICKHOUSE_ADDR, CLICKHOUSE_TEST_PAGE_DAILY_WRITER_USERNAME / _PASSWORD.
func TestWriteDayUnderTheAggregatorsDeadline(t *testing.T) {
	addr := os.Getenv("TEST_CLICKHOUSE_ADDR")
	user, pass := os.Getenv("CLICKHOUSE_TEST_PAGE_DAILY_WRITER_USERNAME"), os.Getenv("CLICKHOUSE_TEST_PAGE_DAILY_WRITER_PASSWORD")
	if addr == "" || user == "" {
		t.Skip("TEST_CLICKHOUSE_ADDR / CLICKHOUSE_TEST_PAGE_DAILY_WRITER_USERNAME not set; skipping the writer deadline test")
	}
	c, err := Open(Config{Addr: []string{addr}, Database: "pulse", Username: user, Password: pass, DialTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute) // aggregator.WorkerTimeout
	defer cancel()
	site := uuid.New().String()
	day := time.Date(2003, 3, 3, 0, 0, 0, 0, time.UTC)
	res, err := c.WriteDay(ctx, site, day, 1, []database.PageDailyRow{{Path: "/a", Pageviews: 3, Visitors: 2}})
	if err != nil {
		t.Fatalf("WriteDay under a 5-minute deadline: %v", err)
	}
	if res.Upserted != 1 {
		t.Fatalf("upserted %d rows, want 1", res.Upserted)
	}
	if n, err := c.DeleteSite(ctx, site); err != nil || n != 1 {
		t.Fatalf("DeleteSite under a 5-minute deadline: %d rows, %v (want 1, nil)", n, err)
	}
}
