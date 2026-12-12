package chdash

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// FunnelDayStatsCHExact is the funnel_daily rollup writer's own arm (PULSE-333 phase 2; the
// visit_rollup and dashboard_rollup writers' arms went with their tables) — it MUST wait for the
// CDC watermark EXACTLY (WaitForWatermarkExact), never the tolerant wait
// every live-read arm uses (FunnelDayStatsCH, VisitorLiveRecencyCH): the conviction self-heal
// depends on it (page_daily's own PageDailyDayCH established the same property first, pinned by
// TestWatermarkExactIgnoresTheTolerance for the shared primitive). This test pins that the writer
// arm actually calls it, rather than the tolerant wait or the interactive row guard — a watermark
// one second behind a 3s tolerance is "caught up" for every live read but must still read
// ErrWatermarkStale here. It needs no reachable ClickHouse: the exact wait fails before the
// function would run its query (newToleranceTestClient points at a closed local address, like
// every other watermark test in this package).
//
// MUTATION CHECK (performed by hand, not left in the tree): swapping the WaitForWatermarkExact call
// for WaitForWatermark (or routing it back through checkRowGuard) makes it go from
// ErrWatermarkStale to a nil error, because a 1s-behind watermark is within the 3s tolerance.
func TestFunnelDayStatsCHExactWaitsExactly(t *testing.T) {
	snap := time.Now()
	wm := &fakeWatermark{value: snap.Add(-time.Second)}
	c := newToleranceTestClient(t, wm, 3*time.Second)
	steps := []database.FunnelStep{{Order: 0, Name: "Home", Value: "/", Type: "exact"}}
	if _, err := c.FunnelDayStatsCHExact(context.Background(), "site", steps, nil, snap.Add(-24*time.Hour), snap, snap, 150*time.Millisecond); !errors.Is(err, ErrWatermarkStale) {
		t.Fatalf("exact wait, watermark 1s behind a 3s tolerance: got %v, want ErrWatermarkStale", err)
	}
}
