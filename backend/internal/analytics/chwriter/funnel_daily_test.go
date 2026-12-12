package chwriter

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
)

// TestWriteFunnelDailyDayUnderAFiveMinuteDeadline writes, rewrites and deletes a funnel day the way
// production does: as the writer identity with its production profile (max_execution_time MAX 180,
// created by cdc-test), from a context whose deadline is far past that ceiling. clickhouse-go sends
// a deadline as max_execution_time = remaining + 5 s, so an unclamped statement is refused before it
// runs (the 10-10-2026 page_daily outage, #1118). The second write is a no-op (nothing changed) and
// the third, after a step is dropped, writes one tombstone at a version above the first write's.
//
// Env: TEST_CLICKHOUSE_ADDR, CLICKHOUSE_TEST_FUNNEL_DAILY_WRITER_USERNAME / _PASSWORD.
//
// MUTATION CHECK: remove chdeadline.Within from WriteFunnelDailyDay and FunnelDailyLiveDay → every
// statement is refused ("shouldn't be greater than 180").
func TestWriteFunnelDailyDayUnderAFiveMinuteDeadline(t *testing.T) {
	addr := os.Getenv("TEST_CLICKHOUSE_ADDR")
	user, pass := os.Getenv("CLICKHOUSE_TEST_FUNNEL_DAILY_WRITER_USERNAME"), os.Getenv("CLICKHOUSE_TEST_FUNNEL_DAILY_WRITER_PASSWORD")
	if addr == "" || user == "" {
		t.Skip("TEST_CLICKHOUSE_ADDR / CLICKHOUSE_TEST_FUNNEL_DAILY_WRITER_USERNAME not set; skipping the funnel_daily writer test")
	}
	c, err := Open(Config{Addr: []string{addr}, Database: "pulse", Username: user, Password: pass, DialTimeout: 5 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	site, funnel := uuid.NewString(), uuid.NewString()
	day := time.Date(2003, 3, 3, 0, 0, 0, 0, time.UTC)
	t.Cleanup(func() { _, _ = c.DeleteFunnelDailySite(context.Background(), site) })
	steps := []database.FunnelDailyCHStep{
		{FunnelID: funnel, StepNo: 1, Reached: 4},
		{FunnelID: funnel, StepNo: 2, Reached: 2, FromPrev: []float64{10, 20}, FromEntry: []float64{10, 20}},
	}
	rs := time.Date(2026, 10, 10, 20, 0, 0, 0, time.UTC)
	res, err := c.WriteFunnelDailyDay(ctx, site, day, rs, []database.FunnelDailyCHFunnelDay{{FunnelID: funnel, Steps: steps}})
	if err != nil {
		t.Fatalf("WriteFunnelDailyDay under a 5-minute deadline: %v", err)
	}
	if res.Upserted != 2 || res.Tombstoned != 0 {
		t.Fatalf("first write %+v, want 2 upserted", res)
	}
	res, err = c.WriteFunnelDailyDay(ctx, site, day, rs.Add(time.Minute), []database.FunnelDailyCHFunnelDay{{FunnelID: funnel, Steps: steps}})
	if err != nil || res.Upserted+res.Tombstoned != 0 {
		t.Fatalf("an unchanged rewrite: %+v, %v (want nothing written)", res, err)
	}
	// An EARLIER read start (a writer that began before the previous lock holder) still outranks it.
	res, err = c.WriteFunnelDailyDay(ctx, site, day, rs.Add(-time.Hour), []database.FunnelDailyCHFunnelDay{{FunnelID: funnel, Steps: steps[:1]}})
	if err != nil || res.Tombstoned != 1 {
		t.Fatalf("a write dropping step 2: %+v, %v (want 1 tombstone)", res, err)
	}
	live, maxV, err := c.FunnelDailyLiveDay(ctx, site, day)
	if err != nil {
		t.Fatal(err)
	}
	if len(live) != 1 || live[0].StepNo != 1 {
		t.Fatalf("live rows %+v, want only step 1 (step 2's tombstone must win although its read start is earlier)", live)
	}
	if maxV <= uint64(rs.UnixMicro()) {
		t.Fatalf("highest version %d, want above the first write's %d", maxV, rs.UnixMicro())
	}
	if n, err := c.DeleteFunnelDailySite(ctx, site); err != nil || n != 1 {
		t.Fatalf("DeleteFunnelDailySite under a 5-minute deadline: %d rows, %v (want 1, nil)", n, err)
	}
}
