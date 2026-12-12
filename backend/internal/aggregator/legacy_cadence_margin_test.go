package aggregator_test

// PR-3 (L4, margin fix, 04-10-2026): DB-backed, end-to-end proof that legacyHealCommitMargin does
// what legacy_cadence_internal_test.go's pure unit tests already pin in isolation — against the
// REAL cycle (agg.RunOnce), real cerberus_decisions rows and real conviction/restore calls, not a
// fabricated convictionSpan.
//
// Both tests below share one shape: seed a day that is "already correctly healed" (a write whose
// computed_at safely clears legacyHealCommitMargin relative to an EARLIER conviction, and is
// still recent enough that the ordinary legacyClosedDayInterval cannot explain a due result
// either), confirm a cycle leaves it alone, then land a NEWER cerberus_decisions row (a fresh
// conviction, or a restore) and confirm the very next cycle rewrites the day and the rewrite
// reflects what changed.

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/aggregator"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestHealDayBecomesDueAgainAfterANewerConviction pins the FIRST half of the margin fix's point:
// a heal day that has already been correctly rewritten past legacyHealCommitMargin does NOT keep
// being rewritten every cycle for the rest of selfHealLookback (the measured 166/193-site-days-
// per-cycle pathology) — but a SECOND, newer conviction landing on the same day still makes it
// due on the very next DUE cycle, exactly as D3 always promised for the FIRST conviction.
//
// The day is 20 days back — outside the 3-day rolling window — so ONLY the self-heal can reach it
// at all, isolating the behaviour under test from the rolling window's own due-ness.
//
// Phase 2 injects t0+6min (RunOnceAt, the same device
// TestSelfHealPicksUpAConvictionRecordedInsideTheGateWindowOnTheNextDuePass uses) rather than
// calling RunOnce again immediately: convictionSpanCache throttles the underlying
// cerberus_decisions re-derivation to once per convictionScanInterval (5min, PR-1 L2a), so a
// second real-time call moments later would still see the CACHED, pre-sessionB span list — a
// property of that cache, not of the margin fix this test is about. Jumping the cycle's own
// clock past convictionScanInterval makes the gate re-derive against the REAL, current
// cerberus_decisions rows (decided_at values are the database's own wall-clock, never the
// injected one) without waiting 6 real minutes.
//
// MUTATION CHECK: revert legacyAggregatorDuePolicy to the pre-margin rule (`if isToday || isHeal {
// return true }`) and the FIRST assertion fails — the day is rewritten on the phase-1 cycle
// despite no new conviction having landed, because the old rule never stopped being due.
func TestHealDayBecomesDueAgainAfterANewerConviction(t *testing.T) {
	c := dbtesting.OpenDB(t)
	pd := dbtesting.UseMemPageDaily(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	ensurePartitions(t, c)

	agg := aggregator.NewAggregator(c, time.Hour)
	ctx := context.Background()
	t0 := time.Now()

	day := t0.UTC().AddDate(0, 0, -20).Truncate(24 * time.Hour)
	date := day.Format("2006-01-02")

	// 5 pageviews that are never convicted, plus two sessions that will be convicted one after
	// the other.
	for i := 0; i < 5; i++ {
		seedPageview(t, c, site.ID, day.Add(10*time.Hour), false)
	}
	sessionA := seedSessionPageviews(t, c, site.ID, day.Add(11*time.Hour), 2)
	sessionB := seedSessionPageviews(t, c, site.ID, day.Add(12*time.Hour), 1)
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM cerberus_decisions WHERE site_id = $1`, site.ID)
	})

	dbtesting.ConvictPrevious(t, c, site.ID, sessionA)
	// Backdate sessionA's OWN decision only (sessionB is not convicted yet, so this WHERE is
	// unambiguous) to simulate "this conviction happened a while ago, and a cycle already wrote
	// the day correctly in response to it" — the state a REAL correctly-healed day would be in by
	// the time a human or a later cycle looks at it again.
	if _, err := c.DB().Exec(
		`UPDATE cerberus_decisions SET decided_at = NOW() - INTERVAL '10 minutes' WHERE site_id = $1`,
		site.ID); err != nil {
		t.Fatalf("backdate sessionA's decision: %v", err)
	}

	// A sentinel, not the real post-sessionA value: this phase is testing whether a cycle
	// rewrites the day AT ALL, not what it computes if it does.
	freezePageDaily(t, pd, site.ID, date, 99)
	// Written 1 minute ago: safely past (decided_at -10m) + legacyHealCommitMargin (5m) = -5m,
	// and well inside legacyClosedDayInterval (30m), so only the heal-margin rule is under test.
	seedLegacyAggregatorState(t, c, site.ID, date, 1*time.Minute)

	agg.RunOnceAt(ctx, t0)
	if got := storedPageviews(t, pd, site.ID, date); got != 99 {
		t.Fatalf("after a cycle with no NEW conviction: pageviews = %d, want the untouched sentinel 99 — "+
			"a heal day whose last write already cleared legacyHealCommitMargin must not be rewritten on every cycle", got)
	}

	// A second, NEWER conviction lands on the same day.
	dbtesting.ConvictPrevious(t, c, site.ID, sessionB)

	agg.RunOnceAt(ctx, t0.Add(6*time.Minute))
	// 5 safe events survive; both convicted sessions (2 + 1) are excluded.
	if got := storedPageviews(t, pd, site.ID, date); got != 5 {
		t.Fatalf("after the newer conviction: pageviews = %d, want 5 — the day must become due again "+
			"and the rewrite must reflect BOTH convictions, not stay at the stale sentinel", got)
	}
}

// TestHealDayBecomesDueAgainAfterARestore is the restore-side mirror: ClearConviction (the
// storage-inversion mark path's release, cerberus.MarkDontDelete's default) writes a FRESH
// cerberus_decisions row with action='restore' (mark_convicted.go) — this pins that it actually
// does, by relying on nothing else: if it did not, this test would fail at the final assertion
// with the day still stuck at its sentinel. See
// TestHealDayBecomesDueAgainAfterANewerConviction's own comment for why phase 2 injects t0+6min
// rather than calling RunOnce again in real time.
//
// MUTATION CHECK: revert legacyAggregatorDuePolicy to the pre-margin rule and the FIRST assertion
// fails, same as the test above — every cycle would rewrite the day regardless of the restore.
func TestHealDayBecomesDueAgainAfterARestore(t *testing.T) {
	c := dbtesting.OpenDB(t)
	pd := dbtesting.UseMemPageDaily(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	ensurePartitions(t, c)

	agg := aggregator.NewAggregator(c, time.Hour)
	ctx := context.Background()
	t0 := time.Now()

	day := t0.UTC().AddDate(0, 0, -20).Truncate(24 * time.Hour)
	date := day.Format("2006-01-02")

	for i := 0; i < 3; i++ {
		seedPageview(t, c, site.ID, day.Add(10*time.Hour), false)
	}
	sessionR := seedSessionPageviews(t, c, site.ID, day.Add(11*time.Hour), 2)
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM cerberus_decisions WHERE site_id = $1`, site.ID)
	})

	dbtesting.ConvictPrevious(t, c, site.ID, sessionR)
	if _, err := c.DB().Exec(
		`UPDATE cerberus_decisions SET decided_at = NOW() - INTERVAL '10 minutes' WHERE site_id = $1`,
		site.ID); err != nil {
		t.Fatalf("backdate the quarantine decision: %v", err)
	}

	freezePageDaily(t, pd, site.ID, date, 99)
	seedLegacyAggregatorState(t, c, site.ID, date, 1*time.Minute)

	agg.RunOnceAt(ctx, t0)
	if got := storedPageviews(t, pd, site.ID, date); got != 99 {
		t.Fatalf("after a cycle with no restore: pageviews = %d, want the untouched sentinel 99 — "+
			"a heal day whose last write already cleared legacyHealCommitMargin must not be rewritten on every cycle", got)
	}

	dbtesting.ReleasePrevious(t, c, site.ID, sessionR)

	agg.RunOnceAt(ctx, t0.Add(6*time.Minute))
	// 3 safe events plus the 2 restored sessionR events.
	if got := storedPageviews(t, pd, site.ID, date); got != 5 {
		t.Fatalf("after the restore: pageviews = %d, want 5 — ClearConviction's own fresh "+
			"cerberus_decisions row (action='restore') must make the day due again on the very next cycle", got)
	}
}
