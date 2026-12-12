package database_test

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// insertFunnelPageview writes one pageview with an explicit device type.
// It exists separately from insertPageview (stats_filtered_pageviews_test.go),
// which hardcodes device_type='desktop': the breakdown-by-device assertions
// need both populations. excluded is set explicitly — NULL is not false in SQL
// and would silently drop the row.
func insertFunnelPageview(t *testing.T, c *database.Client, siteID, sessionID, path, device string, ts time.Time) {
	t.Helper()
	id := uuid.New().String()
	_, err := c.DB().Exec(`
		INSERT INTO events (id, site_id, session_id, event_name, path, device_type, timestamp, excluded)
		VALUES ($1, $2, $3, 'pageview', $4, $5, $6, false)`,
		id, siteID, sessionID, path, device, ts,
	)
	if err != nil {
		t.Fatalf("insert pageview: %v", err)
	}
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM events WHERE id = $1`, id)
	})
}

// The funnel summary (GetFunnelStats) enforces sequential completion: step N
// requires step N-1 first, strictly later in time, within the conversion
// window. The breakdown MUST apply the identical semantics, or the two
// surfaces of one feature disagree in the same UI — measured on prod
// (17-08-2026 audit): funnel / → /pricing → /about reported step 3 = 0 on the
// summary and 9 on the breakdown, because the breakdown counted step-skippers.
//
// The seed reproduces exactly that: session B skips /pricing, session C visits
// the steps in reverse order. Neither may count as reaching step 3.
//
// A live database is required: the defect is in the SQL chaining, so a mocked
// store would prove nothing.
//
// MUTATION CHECK: in funnels_breakdown.go, drop the predecessor join (or the
// `me.timestamp > prev.step_time` ordering) from the chained step CTEs and
// desktop reports 2 visitors at step 3 instead of 1 — this test goes red.
func TestFunnelBreakdownChainsStepsLikeTheSummary(t *testing.T) {
	c := dbtesting.OpenDB(t)
	orgID := dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, orgID)
	ensureEventsPartitions(t, c)

	ctx := context.Background()

	steps := []database.FunnelStep{
		{Order: 0, Name: "Home", Value: "/", Type: "exact"},
		{Order: 1, Name: "Pricing", Value: "/pricing", Type: "exact"},
		{Order: 2, Name: "About", Value: "/about", Type: "exact"},
	}
	funnel, err := c.CreateFunnel(dbtesting.FixtureCtx(ctx), site.ID, "chain-test", "", steps)
	if err != nil {
		t.Fatalf("create funnel: %v", err)
	}

	// A closed window in the past so nothing else drifts in.
	base := time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Second)
	from := base.Add(-time.Hour)
	to := base.Add(3 * time.Hour)

	// A (desktop): completes every step in order — the only chained conversion.
	insertFunnelPageview(t, c, site.ID, "sess-a", "/", "desktop", base)
	insertFunnelPageview(t, c, site.ID, "sess-a", "/pricing", "desktop", base.Add(5*time.Minute))
	insertFunnelPageview(t, c, site.ID, "sess-a", "/about", "desktop", base.Add(10*time.Minute))

	// B (desktop): / then /about — SKIPS step 2. The unchained breakdown
	// counted this at step 3; the summary never did.
	insertFunnelPageview(t, c, site.ID, "sess-b", "/", "desktop", base)
	insertFunnelPageview(t, c, site.ID, "sess-b", "/about", "desktop", base.Add(5*time.Minute))

	// C (desktop): visits the steps in REVERSE order. Its step-1 entry is the
	// last event, so nothing can follow it — a valid entrant that drops at
	// step 1.
	insertFunnelPageview(t, c, site.ID, "sess-c", "/about", "desktop", base)
	insertFunnelPageview(t, c, site.ID, "sess-c", "/pricing", "desktop", base.Add(2*time.Minute))
	insertFunnelPageview(t, c, site.ID, "sess-c", "/", "desktop", base.Add(4*time.Minute))

	// D (mobile): enters and drops immediately: a row of 1 entrant. Until 21-10-2026 a value
	// under 5 entrants was withheld whole (the n>=5 floor); D8 removed it, so it is a row.
	insertFunnelPageview(t, c, site.ID, "sess-d", "/", "mobile", base)

	// E, F (desktop): enter and drop, bringing desktop to 5 entrants.
	insertFunnelPageview(t, c, site.ID, "sess-e", "/", "desktop", base)
	insertFunnelPageview(t, c, site.ID, "sess-f", "/", "desktop", base)

	// G-J (tablet): FOUR entrants, the largest size the floor withheld: a floor put back
	// at its old value of 5 drops this row too (the mobile row covers 2 to 4).
	for _, s := range []string{"sess-g", "sess-h", "sess-i", "sess-j"} {
		insertFunnelPageview(t, c, site.ID, s, "/", "tablet", base)
	}

	// Baseline: the summary's chained counts, which the breakdown must match.
	stats, err := c.GetFunnelStats(ctx, funnel.ID, site.ID, from, to, database.PageFilters{})
	if err != nil {
		t.Fatalf("get funnel stats: %v", err)
	}
	wantCounts := []int{10, 1, 1}
	for i, want := range wantCounts {
		if got := stats.Steps[i].Visitors; got != want {
			t.Fatalf("summary step %d: got %d visitors, want %d", i+1, got, want)
		}
	}

	entryByValue := func(b *database.FunnelBreakdown) map[string]database.FunnelBreakdownEntry {
		m := make(map[string]database.FunnelBreakdownEntry, len(b.Entries))
		for _, e := range b.Entries {
			m[e.Value] = e
		}
		return m
	}
	approx := func(got, want float64) bool { return math.Abs(got-want) < 0.01 }

	t.Run("step 3 by device matches the chained summary", func(t *testing.T) {
		b, err := c.GetFunnelBreakdown(ctx, funnel.ID, site.ID, 2, "device", from, to, database.PageFilters{})
		if err != nil {
			t.Fatalf("get funnel breakdown: %v", err)
		}
		byVal := entryByValue(b)

		desktop, ok := byVal["desktop"]
		if !ok {
			t.Fatalf("no desktop entry in breakdown: %+v", b.Entries)
		}
		if desktop.Entrants != 5 || desktop.Visitors == nil || *desktop.Visitors != 1 {
			t.Errorf("desktop: got %v of %d, want 1 of 5 (B skipped a step, C was out of order)", desktop.Visitors, desktop.Entrants)
		}
		if desktop.Conversion == nil || !approx(*desktop.Conversion, 20.0) {
			t.Errorf("desktop conversion: got %v, want 20", desktop.Conversion)
		}

		// MUTATION CHECK (D8): put a `WHERE entrants >= N` back, for any N from 2 to 5,
		// and the mobile (1) or tablet (4) row goes missing: these assertions go red.
		for value, entrants := range map[string]int{"mobile": 1, "tablet": 4} {
			e, ok := byVal[value]
			if !ok {
				t.Errorf("%s has %d entrant(s) and must be a row, got none: %+v", value, entrants, b.Entries)
				continue
			}
			if e.Entrants != entrants || e.Visitors == nil || *e.Visitors != 0 || e.Conversion == nil || !approx(*e.Conversion, 0) {
				t.Errorf("%s at step 3: got %+v, want 0 of %d at 0%%", value, e, entrants)
			}
		}

		// Every row carries real numbers, and they tie to the chained summary: visitors sum
		// to step 3 (every completer here is desktop), entrants to step 1.
		var sumEntrants, sumVisitors int
		for _, e := range b.Entries {
			sumEntrants += e.Entrants
			if e.Visitors == nil || e.Conversion == nil {
				t.Errorf("published row %q must carry real numbers, got %+v", e.Value, e)
				continue
			}
			sumVisitors += *e.Visitors
		}
		if want := stats.Steps[0].Visitors; sumEntrants != want {
			t.Errorf("sum of published entrants: got %d, want %d (summary step 1)", sumEntrants, want)
		}
		if sumVisitors != stats.Steps[2].Visitors {
			t.Errorf("sum of published visitors: got %d, want %d (summary step 3)", sumVisitors, stats.Steps[2].Visitors)
		}
	})

	t.Run("step 1 by device is the entrant split", func(t *testing.T) {
		b, err := c.GetFunnelBreakdown(ctx, funnel.ID, site.ID, 0, "device", from, to, database.PageFilters{})
		if err != nil {
			t.Fatalf("get funnel breakdown: %v", err)
		}
		byVal := entryByValue(b)
		if e := byVal["desktop"]; e.Entrants != 5 || e.Visitors == nil || *e.Visitors != 5 || e.Conversion == nil || !approx(*e.Conversion, 100) {
			t.Errorf("desktop at step 1: got %+v, want 5 of 5 at 100%%", e)
		}
		for value, n := range map[string]int{"mobile": 1, "tablet": 4} {
			if e := byVal[value]; e.Entrants != n || e.Visitors == nil || *e.Visitors != n || e.Conversion == nil || !approx(*e.Conversion, 100) {
				t.Errorf("%s at step 1: got %+v, want %d of %d at 100%%", value, e, n, n)
			}
		}
	})
}
