package api

import (
	"errors"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/cdc/precut"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// TestDashboardCHUnavailable_FailsFastWithoutDialing: PULSE-236 task 4's guarantee (a build never
// dials a server already known down) kept under PUL-16's rule (no Postgres fallback). Once a
// chdash.Client is known unavailable, a "clickhouse"-mode request stays ELIGIBLE (an outage is not
// a shape the per-card Postgres path should silently serve) and the build site fails it at once
// with database.ErrClickHouseUnavailable. The client is driven unavailable through the REAL
// mechanism (one real probe against a blackholed, non-routable address), not a test hook.
//
// MUTATION CHECK: restoring the pre-PUL-16 `if !cfg.Client.Available() { ...; return false }` in
// chDashboardEligible fails the eligibility assertion; removing dashboardCHAvailable's check makes
// it return nil.
func TestDashboardCHUnavailable_FailsFastWithoutDialing(t *testing.T) {
	// 10.255.255.1 is non-routable: a connection attempt blackholes (no RST, no ICMP), so
	// DialTimeout is what would end a real attempt, not an instant "connection refused".
	cc := chdash.Open(chdash.Config{
		PreCutWatermark: precut.Watermark,
		Addr:            []string{"10.255.255.1:9000"}, Database: "pulse",
		MaxOpenConns: 2, MaxIdleConns: 2, ConnMaxLifetime: time.Minute,
		DialTimeout: 1 * time.Second,
	})
	t.Cleanup(func() { _ = cc.Close() })

	if cc.Available() {
		t.Fatal("a freshly Open'd client must start Available() == false")
	}
	cc.StartAvailabilityProbe(50*time.Millisecond, 1*time.Second)
	deadline := time.Now().Add(5 * time.Second)
	for cc.Available() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if cc.Available() {
		t.Fatal("expected Available() == false after a probe against a blackholed address")
	}

	cfg := DashboardEngineConfig{Mode: "clickhouse", Client: cc}
	if !chDashboardEligible(cfg, "11111111-1111-1111-1111-111111111111", "day", database.PageFilters{}, true) {
		t.Fatal("chDashboardEligible returned false for an unavailable engine; an outage must fail the build, not route it to Postgres")
	}

	before := testutil.ToFloat64(metrics.DashboardEngineErrorTotal.WithLabelValues(string(chdash.ErrorClassUnavailable)))
	fallbackBefore := testutil.ToFloat64(metrics.DashboardEngineFallbackTotal.WithLabelValues(string(chdash.ErrorClassUnavailable)))
	start := time.Now()
	err := dashboardCHAvailable(cc)
	elapsed := time.Since(start)
	if !errors.Is(err, database.ErrClickHouseUnavailable) {
		t.Fatalf("dashboardCHAvailable = %v, want database.ErrClickHouseUnavailable", err)
	}
	// DialTimeout is 1s; a near-instant return proves no dial was attempted.
	if elapsed > 200*time.Millisecond {
		t.Errorf("dashboardCHAvailable took %v while unavailable — want near-instant (no dial attempt), DialTimeout is 1s", elapsed)
	}
	if got := testutil.ToFloat64(metrics.DashboardEngineErrorTotal.WithLabelValues(string(chdash.ErrorClassUnavailable))); got != before+1 {
		t.Errorf("pulse_dashboard_engine_error_total{reason=\"unavailable\"} = %v, want %v", got, before+1)
	}
	if got := testutil.ToFloat64(metrics.DashboardEngineFallbackTotal.WithLabelValues(string(chdash.ErrorClassUnavailable))); got != fallbackBefore {
		t.Errorf("pulse_dashboard_engine_fallback_total{reason=\"unavailable\"} moved (%v -> %v); an outage is an error, not a fallback", fallbackBefore, got)
	}
}

// TestChDashboardEligible_UnavailableInShadowModeCountsSkippedUnavailable is the shadow-mode half
// of the same eligibility short-circuit: chDashboardEligible must count
// compare_total{result="skipped_unavailable"}, not touch the fallback metric at all (shadow mode
// never "falls back" — Postgres was always the one serving the response).
func TestChDashboardEligible_UnavailableInShadowModeCountsSkippedUnavailable(t *testing.T) {
	cc := chdash.Open(chdash.Config{
		PreCutWatermark: precut.Watermark,
		Addr:            []string{"127.0.0.1:1"}, Database: "pulse", // refused at once — fine, this test only needs Available()==false
		MaxOpenConns: 1, MaxIdleConns: 1, ConnMaxLifetime: time.Minute, DialTimeout: 200 * time.Millisecond,
	})
	t.Cleanup(func() { _ = cc.Close() })
	if cc.Available() {
		t.Fatal("a freshly Open'd client must start Available() == false")
	}

	cfg := DashboardEngineConfig{Mode: "shadow", Client: cc}
	before := testutil.ToFloat64(metrics.DashboardEngineCompareTotal.WithLabelValues("skipped_unavailable"))
	fallbackBefore := testutil.ToFloat64(metrics.DashboardEngineFallbackTotal.WithLabelValues(string(chdash.ErrorClassUnavailable)))

	if chDashboardEligible(cfg, "22222222-2222-2222-2222-222222222222", "day", database.PageFilters{}, true) {
		t.Fatal("chDashboardEligible returned true while the client is unavailable")
	}

	after := testutil.ToFloat64(metrics.DashboardEngineCompareTotal.WithLabelValues("skipped_unavailable"))
	if after != before+1 {
		t.Errorf("pulse_dashboard_engine_compare_total{result=\"skipped_unavailable\"} = %v, want %v (+1)", after, before+1)
	}
	fallbackAfter := testutil.ToFloat64(metrics.DashboardEngineFallbackTotal.WithLabelValues(string(chdash.ErrorClassUnavailable)))
	if fallbackAfter != fallbackBefore {
		t.Errorf("shadow mode must not touch pulse_dashboard_engine_fallback_total: got %v, want unchanged %v", fallbackAfter, fallbackBefore)
	}
}

// TestChShadowCompareResult pins the "ch_" prefix convention (dashboard_engine.go's own doc
// comment on chShadowCompareResult) — stale_watermark keeps its established "skipped_watermark"
// spelling, the catch-all "ch_error" is not double-prefixed, and every other reason gets "ch_".
func TestChShadowCompareResult(t *testing.T) {
	for _, tc := range []struct{ reason, want string }{
		{string(chdash.ErrorClassStaleWatermark), "skipped_watermark"},
		{string(chdash.ErrorClassOther), "ch_error"},
		{string(chdash.ErrorClassTimeout), "ch_timeout"},
		{string(chdash.ErrorClassMemoryLimit), "ch_memory_limit"},
		{string(chdash.ErrorClassBusy), "ch_busy"},
		{string(chdash.ErrorClassConfig), "ch_config"},
		{string(chdash.ErrorClassUnavailable), "ch_unavailable"},
		{string(chdash.ErrorClassTooManyRows), "ch_too_many_rows"},
	} {
		if got := chShadowCompareResult(tc.reason); got != tc.want {
			t.Errorf("chShadowCompareResult(%q) = %q, want %q", tc.reason, got, tc.want)
		}
	}
}

// TestChFallbackIsMisconfiguration pins which fallback reasons page as a misconfiguration
// (ERROR, stats.go's own log-level branch) versus ordinary operational fallback traffic (WARN).
func TestChFallbackIsMisconfiguration(t *testing.T) {
	for _, tc := range []struct {
		reason string
		want   bool
	}{
		{string(chdash.ErrorClassConfig), true},
		{string(chdash.ErrorClassTimeout), false},
		{string(chdash.ErrorClassMemoryLimit), false},
		{string(chdash.ErrorClassBusy), false},
		{string(chdash.ErrorClassUnavailable), false},
		{string(chdash.ErrorClassStaleWatermark), false},
		{string(chdash.ErrorClassOther), false},
		{string(chdash.ErrorClassTooManyRows), false},
	} {
		if got := chFallbackIsMisconfiguration(tc.reason); got != tc.want {
			t.Errorf("chFallbackIsMisconfiguration(%q) = %v, want %v", tc.reason, got, tc.want)
		}
	}
}
