package api

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// ══════════════════════════════════════════════════════════════════════════════════════════════
// PULSE-344 — chread_export_event_properties.go's own eligibility/dispatch guards, unit-tested
// without a DB or a live ClickHouse connection (mirrors TestChSeriesEligibleRejectsOffEngine's own
// shape, chread_series_test.go, which states the identical split: the deeper eligibility checks
// (site allow-list, filter compile, import-span) and the leaf's own correctness are the DB-backed
// equivalence suite's job — internal/database/chread_event_properties_stats_equivalence_test.go —
// and the Track G dispatch mechanism itself (chConsumer/database.RouteRead) is already proven
// end to end by chread_consumers_e2e_test.go's three TestTrackG* tests, for the IDENTICAL
// machinery routedEventPropertyStats reuses verbatim (routedTopPagesWithVisitors' own shape).
// What is left to pin here, cheaply, is the two things genuinely NEW in this file.
// ══════════════════════════════════════════════════════════════════════════════════════════════

// TestChEventPropertyStatsEligibleRejectsOffEngine pins chEventPropertyStatsEligible's own first
// two guards (cfg.Mode and cfg.Client) — both must short-circuit BEFORE touching db or site at
// all (a nil *database.Client would panic on LoadImportScope otherwise), so passing nil for both
// here doubles as the proof that neither guard needs a live database to reject an
// off/unconfigured engine.
func TestChEventPropertyStatsEligibleRejectsOffEngine(t *testing.T) {
	siteID := "11111111-1111-1111-1111-111111111111"
	start, end := time.Now().Add(-time.Hour), time.Now()

	t.Run("mode postgres", func(t *testing.T) {
		cfg := DashboardEngineConfig{Mode: "postgres"}
		if chEventPropertyStatsEligible(context.Background(), cfg, nil, nil, siteID, start, end, database.PageFilters{}, nil) {
			t.Fatal("Mode=postgres must never be eligible")
		}
	})
	t.Run("mode unset", func(t *testing.T) {
		cfg := DashboardEngineConfig{}
		if chEventPropertyStatsEligible(context.Background(), cfg, nil, nil, siteID, start, end, database.PageFilters{}, nil) {
			t.Fatal("the zero-value config must never be eligible")
		}
	})
	t.Run("mode clickhouse but no client", func(t *testing.T) {
		cfg := DashboardEngineConfig{Mode: "clickhouse", Client: nil}
		if chEventPropertyStatsEligible(context.Background(), cfg, nil, nil, siteID, start, end, database.PageFilters{}, nil) {
			t.Fatal("Mode=clickhouse with a nil Client must never be eligible")
		}
	})
}

// TestRoutedEventPropertyStatsCallsPostgresLeafWhenUnmarked proves routedEventPropertyStats'
// first line directly: an unmarked ctx (no WithCHConsumer) calls pgLeaf and returns, touching
// neither db nor site — passing nil for both here doubles as that proof, the same way
// TestChSeriesEligibleRejectsOffEngine's nil db/scope args double as theirs. This is the one
// dispatch behaviour genuinely new to this file (chConsumer's own short-circuit is reused
// unchanged from chread_consumers.go, already proven by chConsumerListCtx's own tests, but this
// particular function had never called it before).
func TestRoutedEventPropertyStatsCallsPostgresLeafWhenUnmarked(t *testing.T) {
	called := false
	want := []*database.EventPropertyStat{{EventName: "signup", Property: "plan", Count: 1, Visitors: 1}}
	pgLeaf := func(ctx context.Context) ([]*database.EventPropertyStat, error) {
		called = true
		return want, nil
	}

	got, err := routedEventPropertyStats(context.Background(), nil, nil, time.Time{}, time.Time{}, database.PageFilters{}, 10, nil, pgLeaf)
	if err != nil {
		t.Fatalf("routedEventPropertyStats: %v", err)
	}
	if !called {
		t.Fatal("unmarked ctx: pgLeaf was never called")
	}
	if len(got) != 1 || got[0] != want[0] {
		t.Fatalf("routedEventPropertyStats: got %+v, want the leaf's own result unchanged", got)
	}
}
