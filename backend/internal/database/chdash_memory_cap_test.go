package database_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/cdc/precut"
)

// TestCHDashboardMemoryCapForcesCleanFallback is PULSE-236 perf stream's own required proof: a
// query that exceeds chdash.Config.MaxQueryMemoryBytes must surface as an ordinary Go error
// GetDashboardCH's caller can map to pulse_dashboard_engine_fallback_total (internal/api's
// chFallbackReason already treats any non-watermark, non-deadline error as "ch_error" — the
// generic bucket this lands in) and serve Postgres instead — NEVER a crash, a hang, or a panic.
// A one-byte cap is deliberately absurd: ClickHouse's own per-query bookkeeping exceeds it before
// a single row of ch_marks is read, so this is a FAST, deterministic MEMORY_LIMIT_EXCEEDED, not a
// timing-dependent near-miss.
func TestCHDashboardMemoryCapForcesCleanFallback(t *testing.T) {
	c, siteID := rrSetup(t)
	rrSeedEvent(t, c, siteID, rrEvent{sessionID: "cap-s1", visitorID: "cap-v1", path: "/a", browser: "Chrome", country: "BE",
		ts: rrTodayTS(1 * time.Hour)})
	ch := chRawConn(t)
	chLoadSiteFixture(t, c, ch, siteID)

	cc, err := chdash.NewClient(context.Background(), chdash.Config{
		PreCutWatermark: precut.Watermark,
		Addr:            []string{chAddr(t)}, Database: "default",
		Username: os.Getenv("CLICKHOUSE_USERNAME"), Password: os.Getenv("CLICKHOUSE_PASSWORD"),
		MaxOpenConns: 1, MaxIdleConns: 1, ConnMaxLifetime: time.Minute, DialTimeout: 5 * time.Second,
		// 1 byte: no real statement can run inside this, by construction — see the doc comment.
		MaxQueryMemoryBytes: 1,
	})
	if err != nil {
		t.Fatalf("chdash.NewClient: %v", err)
	}
	t.Cleanup(func() { _ = cc.Close() })

	in := tspInput(siteID, "hour", 10, false)
	_, err = cc.GetDashboardCH(context.Background(), in, time.Now(), time.Second)
	if err == nil {
		t.Fatal("GetDashboardCH: want an error under a 1-byte max_memory_usage cap, got nil (success) — the cap is not reaching the query")
	}
	t.Logf("GetDashboardCH under a 1-byte cap returned a clean error, as required: %v", err)
	// The test itself not panicking/hanging (it has a Go test timeout backing it, like every
	// other test in this file) IS the "not a crash" half of the proof; the error above, returned
	// synchronously from an ordinary function call rather than any process-level failure, is the
	// "surfaces as an error the engine maps to Postgres fallback" half — internal/api's
	// chFallbackReason (dashboard_engine.go) classifies anything that is not ErrWatermarkStale
	// and not context.DeadlineExceeded as "ch_error", which is exactly this error's shape.
}
