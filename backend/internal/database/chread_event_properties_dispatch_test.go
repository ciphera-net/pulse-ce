package database_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
)

// ══════════════════════════════════════════════════════════════════════════════════════════════
// PULSE-236 Track C — GetEventPropertyKeysRouted/GetEventPropertyValuesRouted's own router
// dispatch (plan §3 Track C, issue #970), proven WITHOUT a real ClickHouse connection.
// ══════════════════════════════════════════════════════════════════════════════════════════════
//
// chread_event_properties_equivalence_test.go (and its own NULL-safety/mutation tests) prove the
// SQL — GetEventPropertyKeysCH/GetEventPropertyValuesCH against a real ClickHouse — but every one
// of those calls chdash.Client directly, bypassing GetEventPropertyKeysRouted/
// GetEventPropertyValuesRouted (chread_event_properties.go) and the router dispatch
// (chread_dispatch.go's routeRead) entirely. This file is the other half: a fabricated chArm
// closure (routeRead's own test convention, chread_dispatch_test.go's pgOK/pgErr) in place of a
// real ClickHouse call, proving the ROUTED entry points pick Postgres vs the arm correctly by
// mode, and fail open on an arm error — needs TEST_DATABASE_URL only, no ClickHouse at all, so it
// runs in the ordinary `test.yml` unit/integration gate rather than the heavier chdash-equivalence
// step the SQL-level suite is confined to.

// chreadPropsFakeResolver is this package's own black-box equivalent of
// chread_dispatch_test.go's fakeCHReadResolver (package database, unexported, unreachable from
// here) — the same three-method shape, implementing the exported database.CHReadModeResolver
// seam directly, which is the only thing a database_test file can install.
type chreadPropsFakeResolver struct {
	mode      config.CHReadMode
	available bool
}

func (f *chreadPropsFakeResolver) ModeFor(string) config.CHReadMode { return f.mode }
func (f *chreadPropsFakeResolver) Available() bool                  { return f.available }
func (f *chreadPropsFakeResolver) ShadowSample() float64            { return 0 }

func installChreadPropsResolver(t *testing.T, mode config.CHReadMode, available bool) {
	t.Helper()
	database.SetCHReadModeResolver(&chreadPropsFakeResolver{mode: mode, available: available})
	t.Cleanup(func() { database.SetCHReadModeResolver(nil) })
}

func TestGetEventPropertyKeysRoutedDispatchesByMode(t *testing.T) {
	c, siteID := rrSetup(t)
	day := bruDate(2026, time.October, 9)
	start, end := day, bruDate(2026, time.October, 10).Add(-time.Microsecond)
	// No events seeded at all: the Postgres leaf's own (real, unfabricated) answer for an empty
	// site is an empty/nil slice — used below as "the fallback/off answer" without needing its
	// own fixture.

	t.Run("mode_on_available_uses_the_clickhouse_arm", func(t *testing.T) {
		installChreadPropsResolver(t, config.CHReadOn, true)
		ctx := analytics.WithSurface(context.Background(), "event_properties")
		want := []*database.EventPropertyKey{{Key: "ch-answer", Count: 7}}
		armCalled := false
		chArm := func(context.Context) ([]*database.EventPropertyKey, error) {
			armCalled = true
			return want, nil
		}
		got, err := c.GetEventPropertyKeysRouted(ctx, siteID, "signup", start, end, nil, chArm)
		if err != nil {
			t.Fatalf("GetEventPropertyKeysRouted: %v", err)
		}
		if !armCalled {
			t.Fatal("the ClickHouse arm was never called with mode=on, available")
		}
		if len(got) != 1 || got[0].Key != "ch-answer" || got[0].Count != 7 {
			t.Fatalf("got %+v, want the ClickHouse arm's own result unchanged", got)
		}
	})

	t.Run("mode_off_never_touches_the_clickhouse_arm", func(t *testing.T) {
		installChreadPropsResolver(t, config.CHReadOff, true)
		ctx := analytics.WithSurface(context.Background(), "event_properties")
		chArm := func(context.Context) ([]*database.EventPropertyKey, error) {
			t.Fatal("the ClickHouse arm must never be called when the surface's mode is off")
			return nil, nil
		}
		got, err := c.GetEventPropertyKeysRouted(ctx, siteID, "signup", start, end, nil, chArm)
		if err != nil {
			t.Fatalf("GetEventPropertyKeysRouted: %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("got %+v, want the Postgres leaf's own (empty-site) answer", got)
		}
	})

	t.Run("untagged_ctx_never_touches_the_clickhouse_arm", func(t *testing.T) {
		// No analytics.WithSurface at all — "a leaf with no surface tag runs Postgres exactly
		// as today" (analytics.WithSurface's own doc comment), regardless of what mode is
		// installed.
		installChreadPropsResolver(t, config.CHReadOn, true)
		chArm := func(context.Context) ([]*database.EventPropertyKey, error) {
			t.Fatal("the ClickHouse arm must never be called on an untagged ctx")
			return nil, nil
		}
		got, err := c.GetEventPropertyKeysRouted(context.Background(), siteID, "signup", start, end, nil, chArm)
		if err != nil {
			t.Fatalf("GetEventPropertyKeysRouted: %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("got %+v, want the Postgres leaf's own (empty-site) answer", got)
		}
	})

	t.Run("clickhouse_arm_error_is_returned_never_postgres", func(t *testing.T) {
		// PUL-16: no Postgres fallback — the ClickHouse failure is the caller's answer.
		installChreadPropsResolver(t, config.CHReadOn, true)
		ctx := analytics.WithSurface(context.Background(), "event_properties")
		chErr := errors.New("simulated chdash failure")
		chArm := func(context.Context) ([]*database.EventPropertyKey, error) {
			return nil, chErr
		}
		got, err := c.GetEventPropertyKeysRouted(ctx, siteID, "signup", start, end, nil, chArm)
		if !errors.Is(err, chErr) {
			t.Fatalf("GetEventPropertyKeysRouted error = %v, want the ClickHouse failure (no Postgres fallback)", err)
		}
		if got != nil {
			t.Fatalf("got %+v, want no result alongside the error", got)
		}
	})
}

func TestGetEventPropertyValuesRoutedDispatchesByMode(t *testing.T) {
	c, siteID := rrSetup(t)
	day := bruDate(2026, time.October, 9)
	start, end := day, bruDate(2026, time.October, 10).Add(-time.Microsecond)

	t.Run("mode_on_available_uses_the_clickhouse_arm", func(t *testing.T) {
		installChreadPropsResolver(t, config.CHReadOn, true)
		ctx := analytics.WithSurface(context.Background(), "event_properties")
		want := []*database.EventPropertyValue{{Value: "ch-answer", Count: 3}}
		armCalled := false
		chArm := func(context.Context) ([]*database.EventPropertyValue, error) {
			armCalled = true
			return want, nil
		}
		got, err := c.GetEventPropertyValuesRouted(ctx, siteID, "signup", "plan", start, end, 20, nil, chArm)
		if err != nil {
			t.Fatalf("GetEventPropertyValuesRouted: %v", err)
		}
		if !armCalled {
			t.Fatal("the ClickHouse arm was never called with mode=on, available")
		}
		if len(got) != 1 || got[0].Value != "ch-answer" || got[0].Count != 3 {
			t.Fatalf("got %+v, want the ClickHouse arm's own result unchanged", got)
		}
	})

	t.Run("mode_off_never_touches_the_clickhouse_arm", func(t *testing.T) {
		installChreadPropsResolver(t, config.CHReadOff, true)
		ctx := analytics.WithSurface(context.Background(), "event_properties")
		chArm := func(context.Context) ([]*database.EventPropertyValue, error) {
			t.Fatal("the ClickHouse arm must never be called when the surface's mode is off")
			return nil, nil
		}
		got, err := c.GetEventPropertyValuesRouted(ctx, siteID, "signup", "plan", start, end, 20, nil, chArm)
		if err != nil {
			t.Fatalf("GetEventPropertyValuesRouted: %v", err)
		}
		if len(got) != 0 {
			t.Fatalf("got %+v, want the Postgres leaf's own (empty-site) answer", got)
		}
	})

	t.Run("clickhouse_arm_error_is_returned_never_postgres", func(t *testing.T) {
		// PUL-16: no Postgres fallback — the ClickHouse failure is the caller's answer.
		installChreadPropsResolver(t, config.CHReadOn, true)
		ctx := analytics.WithSurface(context.Background(), "event_properties")
		chErr := errors.New("simulated chdash failure")
		chArm := func(context.Context) ([]*database.EventPropertyValue, error) {
			return nil, chErr
		}
		got, err := c.GetEventPropertyValuesRouted(ctx, siteID, "signup", "plan", start, end, 20, nil, chArm)
		if !errors.Is(err, chErr) {
			t.Fatalf("GetEventPropertyValuesRouted error = %v, want the ClickHouse failure (no Postgres fallback)", err)
		}
		if got != nil {
			t.Fatalf("got %+v, want no result alongside the error", got)
		}
	})
}
