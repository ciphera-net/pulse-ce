package api

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/cdc/precut"
	"github.com/ciphera/pulse-backend/internal/database"
)

// newUnreachableCHClient is a *chdash.Client whose pool points at an address nothing listens on:
// Open does no I/O, so a build that gets past the gate fails on the dial — never a hang, never a
// live ClickHouse.
func newUnreachableCHClient(t *testing.T) *chdash.Client {
	t.Helper()
	cc := chdash.Open(chdash.Config{PreCutWatermark: precut.Watermark, Addr: []string{"127.0.0.1:1"}, Database: "default",
		MaxOpenConns: 1, MaxIdleConns: 1, ConnMaxLifetime: time.Minute, DialTimeout: 200 * time.Millisecond})
	t.Cleanup(func() { _ = cc.Close() })
	return cc
}

// TestSharedBuildWaitsForTheWatermarkBeforeTakingASlot (pulse-backend#1033): the CDC watermark
// wait runs BEFORE sharedBuildOrDirect's build takes a live-concurrency slot, so a build that is
// still waiting for CDC holds no slot. With a gate of ONE slot and a build parked in its watermark
// wait, another caller must still get the slot at once.
//
// Mutation: move the dashboardCHPreWait call after acquireDashboardCHLiveSlot in gatedBuild (or
// drop it, leaving GetDashboardCH's own wait inside the slot) and the probe's acquire is refused
// as busy.
func TestSharedBuildWaitsForTheWatermarkBeforeTakingASlot(t *testing.T) {
	defer cergResetLiveGate()
	SetDashboardCHGateConfig(time.Hour, 1, 30*time.Millisecond)
	cc := newUnreachableCHClient(t)

	entered := make(chan struct{})
	release := make(chan struct{})
	orig := dashboardCHPreWait
	dashboardCHPreWait = func(ctx context.Context, _ *chdash.Client, _ time.Time, _ time.Duration) error {
		close(entered)
		<-release
		return nil
	}
	t.Cleanup(func() { dashboardCHPreWait = orig })

	now := time.Now()
	in := database.TodaySinglePassInput{SiteID: "00000000-0000-0000-0000-0000000000a1",
		StartDate: now.Add(-time.Hour), EndDate: now.Add(-time.Minute), Limit: 10}
	done := make(chan error, 1)
	go func() {
		_, err := sharedBuildOrDirect(context.Background(), DashboardEngineConfig{}, cc, in.SiteID, in, now, time.Second, nil, database.PageFilters{}, false, sharedBuildRawOnly)
		done <- err
	}()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the build never reached its watermark wait")
	}
	probe, err := acquireDashboardCHLiveSlot(context.Background())
	if err != nil {
		t.Fatalf("a build waiting for the CDC watermark holds the only live slot (acquire: %v)", err)
	}
	probe()

	close(release)
	select {
	case err := <-done:
		if errors.Is(err, errDashboardCHBusy) {
			t.Fatalf("the build itself was refused a slot after its wait: %v", err)
		}
		if err == nil {
			t.Fatal("the build succeeded against an unreachable ClickHouse; the test is not exercising the build")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the build never returned")
	}
}

// TestSharedBuildStaleWatermarkNeverTakesASlot: a watermark that does not reach the snapshot ends
// the attempt as ErrWatermarkStale (the caller's "watermark_stale" fallback, exactly as before)
// without ever occupying a slot — the gate stays free for builds that can run.
func TestSharedBuildStaleWatermarkNeverTakesASlot(t *testing.T) {
	defer cergResetLiveGate()
	SetDashboardCHGateConfig(time.Hour, 1, 30*time.Millisecond)
	cc := newUnreachableCHClient(t)

	orig := dashboardCHPreWait
	dashboardCHPreWait = func(context.Context, *chdash.Client, time.Time, time.Duration) error {
		probe, err := acquireDashboardCHLiveSlot(context.Background())
		if err != nil {
			t.Errorf("a slot was taken before the watermark wait: %v", err)
			return chdash.ErrWatermarkStale
		}
		probe()
		return chdash.ErrWatermarkStale
	}
	t.Cleanup(func() { dashboardCHPreWait = orig })

	now := time.Now()
	in := database.TodaySinglePassInput{SiteID: "00000000-0000-0000-0000-0000000000a2",
		StartDate: now.Add(-time.Hour), EndDate: now.Add(-time.Minute), Limit: 10}
	_, err := sharedBuildOrDirect(context.Background(), DashboardEngineConfig{}, cc, in.SiteID, in, now, time.Second, nil, database.PageFilters{}, false, sharedBuildRawOnly)
	if !errors.Is(err, chdash.ErrWatermarkStale) {
		t.Fatalf("err = %v, want ErrWatermarkStale (so the caller's fallback reason stays watermark_stale)", err)
	}
}
