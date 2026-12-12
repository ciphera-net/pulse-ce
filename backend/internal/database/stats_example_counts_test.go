package database_test

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// The two counts behind the two rates (metric info layer, 22-08-2026).
//
// The product shows its work — "83% — 256 of 309 sessions saw exactly one
// page" — and the only way that sentence stays honest is if the numerator
// comes from the same query, over the same predicate, as the rate beside it.
// A client multiplying rate x total would mint a count the server never
// produced, and it would disagree with the rate at every rounding boundary.
//
// These tests pin the tie-out in both directions:
//   - bounce_sessions / SESSIONS == bounce_rate (to floating-point tolerance)
//   - duration_measured_sessions counts exactly the sessions the duration
//     average is taken over — the ones excluded from it are excluded here too.
//
// 🔴 THE DENOMINATOR IS `Sessions`, NEVER `Visitors` (26-08-2026, migration
// 163). Until then `visitors` WAS the session count, so these tie-outs divided
// by it and passed; `visitors` now counts PEOPLE (monthly dedup) while both
// rates stay session-scoped. Dividing by people printed a fraction that could
// not produce the rate beside it — live in production for a few hours. Each
// fixture below therefore seeds a returning visitor, so people < sessions and
// the two can never be silently swapped again.
//
// MUTATION CHECK: change either count's predicate (drop the FILTER, count all
// sessions, use COUNT(*) instead of the single-page CASE) and a case fails.

func TestStatsExampleCountsTieOutWithTheirRates(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM events WHERE site_id = $1`, site.ID) })

	base := time.Date(2026, 8, 12, 10, 0, 0, 0, time.UTC)

	// Two single-page sessions: one with a measured duration, one without any
	// signal at all (no beacon, no second pageview to derive a gap from).
	seedStatsEvent(t, db, site.ID, "sess-ex-single-measured-aaaaaaaa", base, iptr(100), iptr(80))
	seedStatsEvent(t, db, site.ID, "sess-ex-single-unmeasured-bbbbbb", base.Add(time.Minute), nil, nil)
	// One two-page session: not a bounce, and its gap makes it measured.
	seedStatsEvent(t, db, site.ID, "sess-ex-two-page-cccccccccccccccc", base.Add(2*time.Minute), nil, iptr(50))
	seedStatsEvent(t, db, site.ID, "sess-ex-two-page-cccccccccccccccc", base.Add(3*time.Minute), nil, iptr(60))

	// A RETURNING person: two separate sessions carrying the same visitor_id,
	// so people (4) < sessions (5). Without this the two denominators are
	// numerically identical and the test cannot tell them apart.
	seedStatsEventVisitor(t, db, site.ID, "sess-ex-return-1-dddddddddddddd", "vis-ex-returning-person", base.Add(4*time.Minute))
	seedStatsEventVisitor(t, db, site.ID, "sess-ex-return-2-eeeeeeeeeeeeee", "vis-ex-returning-person", base.Add(5*time.Minute))

	start := base.Add(-time.Hour)
	end := base.Add(time.Hour)

	stats, err := db.GetStatsForDateRange(context.Background(), site.ID, start, end, "UTC")
	if err != nil {
		t.Fatalf("GetStatsForDateRange: %v", err)
	}

	// 4 PEOPLE across 5 SESSIONS — the returning visitor is one person.
	if stats.Visitors != 4 {
		t.Fatalf("visitors = %d, want 4 (people)", stats.Visitors)
	}
	if stats.Visits != 5 {
		t.Fatalf("sessions = %d, want 5 (visits)", stats.Visits)
	}
	if stats.Visits == stats.Visitors {
		t.Fatal("fixture is vacuous: people must differ from sessions or the denominators are indistinguishable")
	}
	// Four of the five sessions saw exactly one page.
	if stats.BounceVisits != 4 {
		t.Errorf("bounce_sessions = %d, want 4", stats.BounceVisits)
	}
	// The unmeasured single-pageview session and the two returning-visit rows
	// carry no duration signal; the other two do (a beacon, a measurable gap).
	if stats.DurationMeasuredVisits != 2 {
		t.Errorf("duration_measured_sessions = %d, want 2", stats.DurationMeasuredVisits)
	}

	// The example must tie out with the rate it explains, or a reader can see
	// "67% — 2 of 3" beside a headline that says something else.
	if stats.BounceRate == nil {
		t.Fatal("bounce_rate is nil with sessions present")
	}
	derived := float64(stats.BounceVisits) / float64(stats.Visits) * 100
	if math.Abs(derived-*stats.BounceRate) > 0.001 {
		t.Errorf("bounce_sessions/sessions = %.4f%% disagrees with bounce_rate %.4f%%", derived, *stats.BounceRate)
	}
	// And the wrong denominator must NOT tie out — otherwise this test would
	// pass just as happily against the defect it exists to catch.
	if wrong := float64(stats.BounceVisits) / float64(stats.Visitors) * 100; math.Abs(wrong-*stats.BounceRate) <= 0.001 {
		t.Error("dividing by visitors also ties out — the fixture cannot distinguish people from sessions")
	}
}

func TestFilteredStatsExampleCountsTieOutWithTheirRates(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM events WHERE site_id = $1`, site.ID) })

	base := time.Date(2026, 8, 12, 10, 0, 0, 0, time.UTC)
	seedStatsEvent(t, db, site.ID, "sess-fex-single-aaaaaaaaaaaaaaaa", base, iptr(100), iptr(80))
	seedStatsEvent(t, db, site.ID, "sess-fex-two-page-bbbbbbbbbbbbbb", base.Add(time.Minute), nil, iptr(50))
	seedStatsEvent(t, db, site.ID, "sess-fex-two-page-bbbbbbbbbbbbbb", base.Add(2*time.Minute), nil, iptr(60))
	// Same returning-person shape as the unfiltered case: the filtered query
	// counts DISTINCT sessions (its joins can duplicate rows), so it needs the
	// people-vs-sessions gap just as much.
	seedStatsEventVisitor(t, db, site.ID, "sess-fex-return-1-cccccccccccc", "vis-fex-returning-person", base.Add(3*time.Minute))
	seedStatsEventVisitor(t, db, site.ID, "sess-fex-return-2-dddddddddddd", "vis-fex-returning-person", base.Add(4*time.Minute))

	start := base.Add(-time.Hour)
	end := base.Add(time.Hour)

	// An all-inclusive filter: the counts must survive the filtered code path,
	// which counts DISTINCT sessions because its joins can duplicate rows.
	filters := []database.DimensionFilter{{Dimension: "device", Operator: "is", Values: []string{"desktop"}}}

	stats, err := db.GetFilteredStatsForDateRange(context.Background(), site.ID, start, end, filters)
	if err != nil {
		t.Fatalf("GetFilteredStatsForDateRange: %v", err)
	}

	// 3 PEOPLE across 4 SESSIONS.
	if stats.Visitors != 3 {
		t.Fatalf("visitors = %d, want 3 (people)", stats.Visitors)
	}
	if stats.Visits != 4 {
		t.Fatalf("sessions = %d, want 4 (visits)", stats.Visits)
	}
	if stats.Visits == stats.Visitors {
		t.Fatal("fixture is vacuous: people must differ from sessions")
	}
	if stats.BounceVisits != 3 {
		t.Errorf("bounce_sessions = %d, want 3", stats.BounceVisits)
	}
	if stats.DurationMeasuredVisits != 2 {
		t.Errorf("duration_measured_sessions = %d, want 2", stats.DurationMeasuredVisits)
	}
	if stats.BounceRate == nil {
		t.Fatal("bounce_rate is nil with sessions present")
	}
	derived := float64(stats.BounceVisits) / float64(stats.Visits) * 100
	if math.Abs(derived-*stats.BounceRate) > 0.001 {
		t.Errorf("bounce_sessions/sessions = %.4f%% disagrees with bounce_rate %.4f%%", derived, *stats.BounceRate)
	}
	// And the wrong denominator must NOT tie out — otherwise this test would
	// pass just as happily against the defect it exists to catch.
	if wrong := float64(stats.BounceVisits) / float64(stats.Visitors) * 100; math.Abs(wrong-*stats.BounceRate) <= 0.001 {
		t.Error("dividing by visitors also ties out — the fixture cannot distinguish people from sessions")
	}
}

// A range with no sessions counts zero of each — a measured answer, not the
// absence of one. (The RATES stay nil there; that distinction is pinned by
// TestStatsAveragesAreNullableNotZero.)
func TestStatsExampleCountsAreZeroOnAnEmptyRange(t *testing.T) {
	db := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)

	base := time.Date(2026, 8, 12, 10, 0, 0, 0, time.UTC)
	stats, err := db.GetStatsForDateRange(context.Background(), site.ID, base, base.Add(time.Hour), "UTC")
	if err != nil {
		t.Fatalf("GetStatsForDateRange: %v", err)
	}
	if stats.BounceVisits != 0 || stats.DurationMeasuredVisits != 0 {
		t.Errorf("empty range: counts = %d/%d, want 0/0", stats.BounceVisits, stats.DurationMeasuredVisits)
	}
	if stats.BounceRate != nil {
		t.Errorf("empty range: bounce_rate = %v, want nil", *stats.BounceRate)
	}
}
