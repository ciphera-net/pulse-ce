package database

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// setPostgresEventsRetired turns the ingest cut's read rule on for one test.
func setPostgresEventsRetired(t *testing.T, on bool) {
	t.Helper()
	prev := PostgresEventsRetired()
	SetPostgresEventsRetired(on)
	t.Cleanup(func() { SetPostgresEventsRetired(prev) })
}

// TestRouterNeverAnswersFromPostgresAfterTheCut walks every way the read router reaches its Postgres
// leaf. Before the cut each one runs the leaf (behaviour unchanged); after it each one is refused:
// the leaf never runs, the error is ErrPostgresEventsRetired, and the refusal is counted on
// pulse_analytics_read_fallback_total{reason="refused_<reason>"}.
func TestRouterNeverAnswersFromPostgresAfterTheCut(t *testing.T) {
	const overRange = "daystate: per-day state cannot answer a range over DASHBOARD_CH_MAX_RANGE"
	const overBudget = "filtered build: a range over DASHBOARD_CH_MAX_RANGE is over the raw build's budget"
	cases := []struct {
		name     string
		surface  string
		resolver *fakeCHReadResolver // nil: no router installed
		ctx      func(surface string) context.Context
		chErr    error
		reason   string
	}{
		{"ineligible shape", "cut_ineligible", &fakeCHReadResolver{available: true},
			func(s string) context.Context { return analytics.WithIneligible(context.Background(), s) }, nil, "ineligible"},
		{"over range per-day state could not serve", "cut_over_range",
			&fakeCHReadResolver{available: true, modes: map[string]config.CHReadMode{"cut_over_range": config.CHReadOn}},
			func(s string) context.Context { return analytics.WithSurface(context.Background(), s) }, errors.New(overRange), "daystate_ineligible"},
		{"filtered over the raw build's budget", "cut_over_budget",
			&fakeCHReadResolver{available: true, modes: map[string]config.CHReadMode{"cut_over_budget": config.CHReadOn}},
			func(s string) context.Context { return analytics.WithSurface(context.Background(), s) }, errors.New(overBudget), "filtered_over_budget"},
		{"surface off", "cut_off", &fakeCHReadResolver{available: true},
			func(s string) context.Context { return analytics.WithSurface(context.Background(), s) }, nil, "surface_off"},
		{"surface in shadow", "cut_shadow",
			&fakeCHReadResolver{available: true, sample: 1, modes: map[string]config.CHReadMode{"cut_shadow": config.CHReadShadow}},
			func(s string) context.Context { return analytics.WithSurface(context.Background(), s) }, nil, "surface_shadow"},
		{"inside a fallback", "cut_nested",
			&fakeCHReadResolver{available: true, modes: map[string]config.CHReadMode{"cut_nested": config.CHReadOn}},
			func(s string) context.Context {
				return analytics.MarkFallback(analytics.WithSurface(context.Background(), s))
			}, nil, "nested_fallback"},
		{"no router installed", "cut_no_router", nil,
			func(s string) context.Context { return analytics.WithSurface(context.Background(), s) }, nil, "no_router"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.resolver != nil {
				installCHReadResolver(t, tc.resolver)
			} else {
				installCHReadResolver(t, nil)
			}
			run := func() (string, bool, error) {
				var pgRan atomic.Bool
				got, err := routeRead(tc.ctx(tc.surface), func(context.Context) (string, error) {
					pgRan.Store(true)
					return "postgres", nil
				}, func(context.Context) (string, error) {
					if tc.chErr != nil {
						return "", tc.chErr
					}
					return "clickhouse", nil
				})
				return got, pgRan.Load(), err
			}

			// Before the cut: the Postgres leaf answers (this is the behaviour the cut must not keep).
			setPostgresEventsRetired(t, false)
			got, pgRan, err := run()
			if err != nil || !pgRan || got != "postgres" {
				t.Fatalf("before the cut: got (%q, pgRan=%v, %v); want the Postgres leaf's answer", got, pgRan, err)
			}
			waitShadowIdle(t)

			// After the cut: refused.
			setPostgresEventsRetired(t, true)
			refused := metrics.AnalyticsReadFallbackTotal.WithLabelValues(tc.surface, RefusedReason(tc.reason))
			before := testutil.ToFloat64(refused)
			got, pgRan, err = run()
			if pgRan {
				t.Fatalf("after the cut the Postgres leaf ran (answer %q): Postgres `events` is frozen at the cut", got)
			}
			if !errors.Is(err, ErrPostgresEventsRetired) {
				t.Fatalf("after the cut: err = %v; want ErrPostgresEventsRetired", err)
			}
			var refusal *PostgresReadRefusedError
			if !errors.As(err, &refusal) || refusal.Surface != tc.surface || refusal.Reason != tc.reason {
				t.Fatalf("after the cut: refusal %+v; want surface %q reason %q", refusal, tc.surface, tc.reason)
			}
			if d := testutil.ToFloat64(refused) - before; d != 1 {
				t.Fatalf("pulse_analytics_read_fallback_total{surface=%q,reason=%q} moved by %v; want 1", tc.surface, RefusedReason(tc.reason), d)
			}
		})
	}
}

// TestRouterStillServesClickHouseAfterTheCut: the rule refuses only Postgres answers. An "on"
// surface answered by ClickHouse is served as before.
func TestRouterStillServesClickHouseAfterTheCut(t *testing.T) {
	installCHReadResolver(t, &fakeCHReadResolver{available: true, modes: map[string]config.CHReadMode{"cut_served": config.CHReadOn}})
	setPostgresEventsRetired(t, true)
	got, err := routeRead(analytics.WithSurface(context.Background(), "cut_served"), pgOK("postgres"),
		func(context.Context) (string, error) { return "clickhouse", nil })
	if err != nil || got != "clickhouse" {
		t.Fatalf("got (%q, %v); want ClickHouse's answer", got, err)
	}
	// A real ClickHouse failure stays the classified ClickHouse error it was before the cut.
	_, err = routeRead(analytics.WithSurface(context.Background(), "cut_served"), pgOK("postgres"),
		func(context.Context) (string, error) { return "", errors.New("code: 241, MEMORY_LIMIT_EXCEEDED") })
	if err == nil || errors.Is(err, ErrPostgresEventsRetired) {
		t.Fatalf("a ClickHouse failure after the cut: %v; want the ClickHouse error, not a refusal", err)
	}
}

// TestRouterRefusesAnUntaggedReadAfterTheCut (Phase 4 §4A.15): a routed read whose ctx carries
// neither a surface nor an ineligible mark ran its Postgres leaf whatever the cut said. Every
// production call site tags its ctx today; after the cut a future one that does not is refused and
// counted, never answered from the frozen table. Before the cut it still runs the leaf.
//
// Mutation check: drop the PostgresEventsRetired branch in routeRead's untagged path and the leaf runs.
func TestRouterRefusesAnUntaggedReadAfterTheCut(t *testing.T) {
	installCHReadResolver(t, &fakeCHReadResolver{available: true, modes: map[string]config.CHReadMode{}})
	setPostgresEventsRetired(t, true)
	refused := metrics.AnalyticsReadFallbackTotal.WithLabelValues(UntaggedRead, RefusedReason("untagged"))
	before := testutil.ToFloat64(refused)
	ran := false
	_, err := routeRead(context.Background(), func(context.Context) (string, error) { ran = true; return "postgres", nil },
		func(context.Context) (string, error) { return "clickhouse", nil })
	var refusal *PostgresReadRefusedError
	if ran || !errors.As(err, &refusal) || refusal.Surface != UntaggedRead {
		t.Fatalf("an untagged routed read after the cut: ran=%v err=%v; want refused as %q", ran, err, UntaggedRead)
	}
	if d := testutil.ToFloat64(refused) - before; d != 1 {
		t.Fatalf("the refusal was counted %v times; want 1", d)
	}
	setPostgresEventsRetired(t, false)
	got, err := routeRead(context.Background(), pgOK("postgres"), func(context.Context) (string, error) { return "clickhouse", nil })
	if err != nil || got != "postgres" {
		t.Fatalf("an untagged routed read before the cut: (%q, %v); want the Postgres leaf's answer", got, err)
	}
}

// TestRouteIneligibleRefusesAfterTheCut: the call sites that decide eligibility themselves
// (RouteIneligible) are refused the same way.
func TestRouteIneligibleRefusesAfterTheCut(t *testing.T) {
	setPostgresEventsRetired(t, true)
	ran := false
	_, err := RouteIneligible(context.Background(), "cut_direct", func(context.Context) (int, error) { ran = true; return 1, nil })
	if ran || !errors.Is(err, ErrPostgresEventsRetired) {
		t.Fatalf("RouteIneligible after the cut: ran=%v err=%v; want a refusal", ran, err)
	}
	setPostgresEventsRetired(t, false)
	n, err := RouteIneligible(context.Background(), "cut_direct", func(context.Context) (int, error) { return 7, nil })
	if err != nil || n != 7 {
		t.Fatalf("RouteIneligible before the cut: (%d, %v); want the leaf's answer", n, err)
	}
}

// TestRouterRefusesARangeStillBeingPreparedAsPreparing: after the cut, a range per-day state could not serve is
// refused (daystate_ineligible) whatever its cause, counted the same way; when the ClickHouse arm's error carries
// ErrRangePreparing (the day-state builder has still to build its days) the refusal says so, so the API can answer
// "try again in a moment". Every other refusal, and the plain over-range one, is not Preparing.
//
// MUTATION CHECK: routeRead calling RefusePostgresRead (dropping the cause) fails the preparing case;
// PostgresReadRefusedError.Is matching ErrRangePreparing whatever Preparing says fails the plain case.
func TestRouterRefusesARangeStillBeingPreparedAsPreparing(t *testing.T) {
	const surface = "cut_over_range_preparing"
	installCHReadResolver(t, &fakeCHReadResolver{available: true, modes: map[string]config.CHReadMode{surface: config.CHReadOn}})
	setPostgresEventsRetired(t, true)
	overRange := errors.New("daystate: per-day state cannot answer a range over DASHBOARD_CH_MAX_RANGE")
	refused := metrics.AnalyticsReadFallbackTotal.WithLabelValues(surface, RefusedReason("daystate_ineligible"))

	for _, tc := range []struct {
		name          string
		chErr         error
		wantPreparing bool
	}{
		{"the builder has still to build the range's days", fmt.Errorf("%w (%w)", overRange, ErrRangePreparing), true},
		{"a range it never builds", overRange, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := testutil.ToFloat64(refused)
			ran := false
			_, err := routeRead(analytics.WithSurface(context.Background(), surface), func(context.Context) (string, error) {
				ran = true
				return "postgres", nil
			}, func(context.Context) (string, error) { return "", tc.chErr })
			if ran {
				t.Fatal("the Postgres leaf ran after the cut")
			}
			var refusal *PostgresReadRefusedError
			if !errors.As(err, &refusal) || refusal.Reason != "daystate_ineligible" || !errors.Is(err, ErrPostgresEventsRetired) {
				t.Fatalf("err = %v; want a daystate_ineligible refusal", err)
			}
			if refusal.Preparing != tc.wantPreparing || errors.Is(err, ErrRangePreparing) != tc.wantPreparing {
				t.Fatalf("Preparing = %v, errors.Is(ErrRangePreparing) = %v; want %v", refusal.Preparing, errors.Is(err, ErrRangePreparing), tc.wantPreparing)
			}
			// * The router's own wrapping keeps both answers reachable, as the handlers receive it.
			if wrapped := fmt.Errorf("stats: %w", err); errors.Is(wrapped, ErrRangePreparing) != tc.wantPreparing {
				t.Fatal("a wrapped refusal lost its Preparing mark")
			}
			if d := testutil.ToFloat64(refused) - before; d != 1 {
				t.Fatalf("refused_daystate_ineligible moved by %v; want 1 (a preparing refusal is counted like any other)", d)
			}
		})
	}

	// * A refusal without a cause is never Preparing, and Preparing matches nothing but its own sentinel.
	plain := RefusePostgresRead("cut_plain", "ineligible")
	if errors.Is(plain, ErrRangePreparing) {
		t.Error("a refusal with no cause is Preparing")
	}
	if p := (&PostgresReadRefusedError{Surface: "s", Reason: "r", Preparing: true}); errors.Is(p, ErrImportedHistoryNotReady) || !errors.Is(p, ErrPostgresEventsRetired) {
		t.Error("a Preparing refusal must match ErrPostgresEventsRetired and ErrRangePreparing only")
	}
}
