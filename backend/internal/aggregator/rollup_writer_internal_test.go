package aggregator

// White-box tests (package aggregator, not aggregator_test) for the PULSE-182 fix-round's
// internal mechanics that an external test cannot reach directly: markConvictionDirtyRollups'
// idempotency, finishRollupWrite's compare-and-clear, and buildDueList's ordering.

import (
	"context"
	"database/sql"
	"log/slog"
	"math"
	"os"
	"reflect"
	"sort"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/google/uuid"
)

// TestFinishRollupWriteClearsOnlyAnUnchangedDirtyMark pins decision 3's compare-and-clear
// directly: a snapshot that is STILL current clears dirty_since; a snapshot that has gone stale
// (something bumped dirty_since again after the snapshot was taken) does NOT clear it, and does
// not touch computed_at/duration_ms either.
func TestFinishRollupWriteClearsOnlyAnUnchangedDirtyMark(t *testing.T) {
	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	ctx := context.Background()
	date := "2026-11-01"
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM rollup_state WHERE site_id = $1`, site.ID) })

	// * Case 1: dirty_since IS the snapshot the write observed -> clears.
	t1 := time.Date(2026, 11, 1, 10, 0, 0, 0, time.UTC)
	if _, err := c.DB().Exec(
		`INSERT INTO rollup_state (site_id, date, kind, dirty_since) VALUES ($1, $2::date, 'funnels', $3)`,
		site.ID, date, t1,
	); err != nil {
		t.Fatalf("seed rollup_state: %v", err)
	}

	tx, err := c.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if err := finishRollupWrite(ctx, tx, site.ID, date, RollupKindFunnels, 42, sql.NullTime{Time: t1, Valid: true}); err != nil {
		t.Fatalf("finishRollupWrite (unchanged snapshot): %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}

	var dirtySince sql.NullTime
	var durationMs int
	if err := c.DB().QueryRow(
		`SELECT dirty_since, duration_ms FROM rollup_state WHERE site_id = $1 AND date = $2::date AND kind = 'funnels'`,
		site.ID, date,
	).Scan(&dirtySince, &durationMs); err != nil {
		t.Fatalf("read back: %v", err)
	}
	if dirtySince.Valid {
		t.Errorf("dirty_since = %v after a write whose snapshot was unchanged, want NULL (cleared)", dirtySince.Time)
	}
	if durationMs != 42 {
		t.Errorf("duration_ms = %d, want 42", durationMs)
	}

	// * Case 2: dirty_since has been bumped to t2 AFTER the write's snapshot (t1) was taken —
	// * the write's own finishRollupWrite call still uses its STALE t1 snapshot, simulating a
	// * dirty-mark that landed mid-write. Must NOT clear, and must NOT record this write either.
	t2 := time.Date(2026, 11, 1, 10, 0, 5, 0, time.UTC)
	if _, err := c.DB().Exec(
		`UPDATE rollup_state SET dirty_since = $3 WHERE site_id = $1 AND date = $2::date`,
		site.ID, date, t2,
	); err != nil {
		t.Fatalf("bump dirty_since: %v", err)
	}

	tx2, err := c.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if err := finishRollupWrite(ctx, tx2, site.ID, date, RollupKindFunnels, 999, sql.NullTime{Time: t1, Valid: true}); err != nil {
		t.Fatalf("finishRollupWrite (stale snapshot): %v", err)
	}
	if err := tx2.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}

	if err := c.DB().QueryRow(
		`SELECT dirty_since, duration_ms FROM rollup_state WHERE site_id = $1 AND date = $2::date AND kind = 'funnels'`,
		site.ID, date,
	).Scan(&dirtySince, &durationMs); err != nil {
		t.Fatalf("read back: %v", err)
	}
	if !dirtySince.Valid || !dirtySince.Time.Equal(t2) {
		t.Errorf("dirty_since = %v after a write with a STALE snapshot, want it to remain %v (a fresher mark must survive a write that never saw it)", dirtySince, t2)
	}
	if durationMs != 42 {
		t.Errorf("duration_ms = %d after the stale-snapshot write, want it to remain 42 (that write must not be recorded as having run)", durationMs)
	}
}

// TestFinishRollupWriteInsertsAFreshRowWithNoDirtyMark pins the first-ever-write case: no
// rollup_state row exists yet (dirtySnapshot is the zero value, NULL), and the INSERT path (no
// ON CONFLICT) must apply unconditionally.
func TestFinishRollupWriteInsertsAFreshRowWithNoDirtyMark(t *testing.T) {
	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	ctx := context.Background()
	date := "2026-11-02"
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM rollup_state WHERE site_id = $1`, site.ID) })

	tx, err := c.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin: %v", err)
	}
	if err := finishRollupWrite(ctx, tx, site.ID, date, RollupKindFunnels, 7, sql.NullTime{}); err != nil {
		t.Fatalf("finishRollupWrite: %v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}

	var dirtySince sql.NullTime
	var durationMs int
	var computedAt sql.NullTime
	if err := c.DB().QueryRow(
		`SELECT dirty_since, duration_ms, computed_at FROM rollup_state WHERE site_id = $1 AND date = $2::date AND kind = 'funnels'`,
		site.ID, date,
	).Scan(&dirtySince, &durationMs, &computedAt); err != nil {
		t.Fatalf("read back: %v", err)
	}
	if dirtySince.Valid {
		t.Errorf("dirty_since = %v for a fresh row, want NULL", dirtySince.Time)
	}
	if durationMs != 7 {
		t.Errorf("duration_ms = %d, want 7", durationMs)
	}
	if !computedAt.Valid {
		t.Errorf("computed_at not set for a fresh row")
	}
}

// TestMarkConvictionDirtyRollupsIsIdempotentAgainstRederivation pins the property
// markConvictionDirtyRollups' own doc comment names: re-deriving from the SAME conviction within
// the SAME 48h lookback window must mark a site-day dirty ONCE, not on every pass for the whole
// window — without the computed_at-vs-decided_at guard, a (site, date) already picked up and
// rewritten would be marked dirty again on the very next pass, reproducing the "unthrottled every
// cycle for 48h" shape this decoupling exists to remove.
func TestMarkConvictionDirtyRollupsIsIdempotentAgainstRederivation(t *testing.T) {
	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	if _, err := c.DB().Exec(`SELECT create_monthly_partition($1)`, 0); err != nil {
		t.Fatalf("partition: %v", err)
	}
	ctx := context.Background()
	day := time.Now().UTC().Truncate(24 * time.Hour)
	date := day.Format("2006-01-02")
	start, end := day, day.AddDate(0, 0, 1)

	seedRollupEventInternal(t, c, site.ID, "idem-s1", "idem-v1", day.Add(9*time.Hour))
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM rollup_state WHERE site_id = $1`, site.ID)
		_, _ = c.DB().Exec(`DELETE FROM cerberus_decisions WHERE site_id = $1`, site.ID)
	})

	// Write once (sets computed_at = T0), then convict (writes a cerberus_decisions row with
	// decided_at > T0).
	if _, err := WriteKindRollupForDay(ctx, c, RollupKindFunnels, site.ID, start, end, DayKindToday); err != nil {
		t.Fatalf("WriteKindRollupForDay: %v", err)
	}
	dbtesting.ConvictPrevious(t, c, site.ID, "idem-s1")

	// Pass 1: computed_at (T0) predates the conviction's decided_at -> marks dirty.
	if err := markConvictionDirtyRollups(ctx, c, time.Now().Add(-selfHealLookback)); err != nil {
		t.Fatalf("markConvictionDirtyRollups (pass 1): %v", err)
	}
	dirtyAfterPass1 := readDirtySince(t, c, site.ID, date)
	if !dirtyAfterPass1.Valid {
		t.Fatalf("dirty_since not set after pass 1 — the conviction should have marked this site-day dirty")
	}

	// Pass 2, immediately after, SAME conviction still well within the lookback: must NOT bump
	// dirty_since again (it is already dirty) — this is the dirty_since IS NULL guard.
	if err := markConvictionDirtyRollups(ctx, c, time.Now().Add(-selfHealLookback)); err != nil {
		t.Fatalf("markConvictionDirtyRollups (pass 2): %v", err)
	}
	dirtyAfterPass2 := readDirtySince(t, c, site.ID, date)
	if !dirtyAfterPass2.Time.Equal(dirtyAfterPass1.Time) {
		t.Errorf("dirty_since changed from %v to %v across two passes with no intervening write — an already-dirty row must not be re-marked", dirtyAfterPass1.Time, dirtyAfterPass2.Time)
	}

	// Now simulate the RollupWriter picking it up: a real write clears dirty_since and advances
	// computed_at to AFTER the conviction's decided_at.
	if _, err := WriteKindRollupForDay(ctx, c, RollupKindFunnels, site.ID, start, end, DayKindDirty); err != nil {
		t.Fatalf("WriteKindRollupForDay (pickup): %v", err)
	}
	if dirty := readDirtySince(t, c, site.ID, date); dirty.Valid {
		t.Fatalf("precondition: dirty_since still set after the pickup write, want NULL")
	}

	// Pass 3: the SAME conviction is still inside the 48h lookback and will be re-derived again
	// (selfHealLookback is not a cursor) — but computed_at is now AFTER its decided_at, so this
	// must NOT re-mark the row dirty. This is the property the whole function exists for.
	if err := markConvictionDirtyRollups(ctx, c, time.Now().Add(-selfHealLookback)); err != nil {
		t.Fatalf("markConvictionDirtyRollups (pass 3): %v", err)
	}
	if dirty := readDirtySince(t, c, site.ID, date); dirty.Valid {
		t.Errorf("dirty_since = %v after re-deriving the SAME already-incorporated conviction — it must stay NULL, or this site-day would be rewritten every ~45s pass for the rest of the 48h lookback", dirty.Time)
	}
}

// readDirtySince reads ONE kind's dirty_since — rollup_state's primary key is
// (site_id, date, kind) (PULSE-182 lane contract), so an unqualified read over a (site, date)
// with more than one registered kind would scan an arbitrary row of several. Every call site in
// this file writes the funnels kind (the one registered kind since the dashboard kind was retired,
// PUL-17 Phase 2), hence the fixed "funnels" kind rather than a parameter every caller would
// otherwise have to repeat identically.
func readDirtySince(t *testing.T, c *database.Client, siteID, date string) sql.NullTime {
	t.Helper()
	var dirty sql.NullTime
	if err := c.DB().QueryRow(
		`SELECT dirty_since FROM rollup_state WHERE site_id = $1 AND date = $2::date AND kind = 'funnels'`, siteID, date,
	).Scan(&dirty); err != nil {
		t.Fatalf("read dirty_since: %v", err)
	}
	return dirty
}

// seedRollupEventInternal is a minimal event seed for this file's white-box tests — the external
// rollups_test.go's own seedRollupEvent is in package aggregator_test and not importable here.
func seedRollupEventInternal(t *testing.T, c *database.Client, siteID, sessionID, visitorID string, ts time.Time) {
	t.Helper()
	id := uuid.New().String()
	_, err := c.DB().Exec(`
		INSERT INTO events (id, site_id, session_id, visitor_id, event_name, path, device_type, timestamp, excluded)
		VALUES ($1, $2, $3, $4, 'pageview', '/idem', 'desktop', $5, false)`,
		id, siteID, sessionID, visitorID, ts,
	)
	if err != nil {
		t.Fatalf("seed event: %v", err)
	}
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM events WHERE id = $1`, id) })
}

// TestSortRollupDueItemsOrdersTiersThenOverdueThenRoundRobinThenClosed pins the CURRENT (A2+A3,
// PULSE-182 fix-round w3) ordering contract directly against the sort, without needing to
// fabricate real due-ness via wall-clock timing or a DB: tier first; within the today tier,
// ascending `within` (A2's due_at — the MOST overdue, i.e. the smallest due_at, first, with
// never-written's -Inf sorting ahead of everything); within the dirty tier, round-robin rank
// FIRST and age only as the tiebreak within a rank (A3); then closed days.
func TestSortRollupDueItemsOrdersTiersThenOverdueThenRoundRobinThenClosed(t *testing.T) {
	items := []rollupDueItem{
		{siteID: "closed-a", tier: rollupTierClosed, within: 0},
		// "today-overdue" became due LONGER ago (smaller due_at) than "today-less-overdue" — it
		// must sort first even though it says nothing about which site is bigger or slower.
		{siteID: "today-less-overdue", tier: rollupTierToday, within: 9000},
		{siteID: "today-overdue", tier: rollupTierToday, within: 10},
		{siteID: "today-never-written", tier: rollupTierToday, within: math.Inf(-1)},
		// Dirty tier: site B's rank-0 row is YOUNGER than site A's rank-1 row, yet must still
		// sort BEFORE it — rank beats age (A3's whole point: round robin, not global oldest-first).
		{siteID: "dirty-siteA", date: "d2", tier: rollupTierDirty, within: 50, rrRank: 1},
		{siteID: "dirty-siteB", date: "d1", tier: rollupTierDirty, within: 400, rrRank: 0},
		{siteID: "dirty-siteA", date: "d1", tier: rollupTierDirty, within: 100, rrRank: 0},
	}
	sortRollupDueItems(items)

	type want struct{ site, date string }
	wantOrder := []want{
		{"today-never-written", ""},
		{"today-overdue", ""},
		{"today-less-overdue", ""},
		// rank 0 group: siteA's d1 (within=100) sorts before siteB's d1 (within=400) — both rank
		// 0, so age breaks the tie, oldest first.
		{"dirty-siteA", "d1"},
		{"dirty-siteB", "d1"},
		// rank 1 group, AFTER every rank-0 row regardless of age.
		{"dirty-siteA", "d2"},
		{"closed-a", ""},
	}
	if len(items) != len(wantOrder) {
		t.Fatalf("got %d items, want %d", len(items), len(wantOrder))
	}
	for i, w := range wantOrder {
		if items[i].siteID != w.site || items[i].date != w.date {
			t.Errorf("position %d: got (%q,%q), want (%q,%q) — full order: %+v", i, items[i].siteID, items[i].date, w.site, w.date, items)
		}
	}
}

// TestRollupDuePolicyTodayNeverWrittenSortsBeforeEveryOverdueRow pins A2's "never-written first"
// half directly: a row that has never been computed at all is more urgent than any row that has
// merely gone overdue, however long ago, because there is no completed write to be overdue FROM.
func TestRollupDuePolicyTodayNeverWritten(t *testing.T) {
	now := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	due, within := rollupDuePolicy(now, rollupStateRow{}, true)
	if !due {
		t.Fatalf("a never-written row must be due, got due=false")
	}
	if !math.IsInf(within, -1) {
		t.Errorf("within = %v, want -Inf (never-written sorts before every overdue row)", within)
	}
}

// TestRollupDuePolicyTodayOverdueOrdering pins A2's "most overdue first" half with an injected
// clock and no DB: a site whose last write was SLOW (and is therefore held to a looser interval,
// decision 3's max(60s, 10×duration_ms)) is not due yet at an age that a FAST site's row would
// already be flagged overdue at — and once both ARE due, the row that became due EARLIER (the
// more overdue one) carries the smaller `within`, so it sorts first regardless of which site is
// "bigger". This is the direct replacement for the pre-w3 "smallest duration first" rule, which
// this same clock/state would have ordered the OPPOSITE way (fast site first, unconditionally).
func TestRollupDuePolicyTodayOverdueOrdering(t *testing.T) {
	now := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)

	fastSite := rollupStateRow{
		computedAt: sql.NullTime{Time: now.Add(-90 * time.Second), Valid: true}, // 90s ago
		durationMs: sql.NullInt64{Int64: 500, Valid: true},                      // threshold: max(60s, 5s) = 60s
	}
	slowSite := rollupStateRow{
		computedAt: sql.NullTime{Time: now.Add(-90 * time.Second), Valid: true}, // SAME age, 90s ago
		durationMs: sql.NullInt64{Int64: 20_000, Valid: true},                   // threshold: max(60s, 200s) = 200s
	}

	fastDue, fastWithin := rollupDuePolicy(now, fastSite, true)
	slowDue, _ := rollupDuePolicy(now, slowSite, true)

	if !fastDue {
		t.Errorf("fastSite: due=false, want true (90s age >= 60s threshold)")
	}
	if slowDue {
		t.Errorf("slowSite: due=true, want false (90s age < 200s threshold — not due yet, by design)")
	}

	// Now give the slow site enough age to ALSO be due, but LESS overdue than the fast one —
	// the fast site became due at (now-90s)+60s = now-30s; the slow site becomes due at
	// (now-250s)+200s = now-50s, i.e. EARLIER — so once both are due, the SLOW site, having
	// been overdue for LONGER, must sort first (smaller `within`) even though it is the larger,
	// slower site — the opposite of the pre-fix "smallest duration first" rule.
	slowSiteNowDue := rollupStateRow{
		computedAt: sql.NullTime{Time: now.Add(-250 * time.Second), Valid: true},
		durationMs: sql.NullInt64{Int64: 20_000, Valid: true},
	}
	slowDue2, slowWithin2 := rollupDuePolicy(now, slowSiteNowDue, true)
	if !slowDue2 {
		t.Fatalf("slowSiteNowDue: due=false, want true")
	}
	if !(slowWithin2 < fastWithin) {
		t.Errorf("slow site's due_at (%v) is not earlier than the fast site's (%v) — the more-overdue row must sort first", slowWithin2, fastWithin)
	}
}

// TestRollupDuePolicyClosedDayThirtyMinuteInterval pins decision 3's closed-day threshold (B4):
// a non-today row is due once it has been 30 minutes since its last write, never earlier, and
// duration_ms plays NO part in a closed day's threshold (only today's).
func TestRollupDuePolicyClosedDayThirtyMinuteInterval(t *testing.T) {
	now := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)

	notYet := rollupStateRow{computedAt: sql.NullTime{Time: now.Add(-29 * time.Minute), Valid: true}}
	if due, _ := rollupDuePolicy(now, notYet, false); due {
		t.Errorf("closed day at 29m old: due=true, want false (threshold is 30m)")
	}

	justDue := rollupStateRow{computedAt: sql.NullTime{Time: now.Add(-30 * time.Minute), Valid: true}}
	if due, _ := rollupDuePolicy(now, justDue, false); !due {
		t.Errorf("closed day at exactly 30m old: due=false, want true")
	}

	// duration_ms must not loosen a closed day's threshold the way it loosens today's.
	slowButClosed := rollupStateRow{
		computedAt: sql.NullTime{Time: now.Add(-40 * time.Minute), Valid: true},
		durationMs: sql.NullInt64{Int64: 600_000, Valid: true}, // would push TODAY's threshold to 6000s
	}
	if due, _ := rollupDuePolicy(now, slowButClosed, false); !due {
		t.Errorf("closed day at 40m old with a slow last duration: due=false, want true — duration_ms must not apply to closed days")
	}
}

// TestRollupDuePolicyDirtyAlwaysDueRegardlessOfAgeForClosedDays pins decision 3's "a dirty row is
// due regardless of how recently it was last computed" rule for CLOSED rows only — L3 (see
// TestRollupDuePolicyTodayThrottleAppliesEvenWhenDirty below) narrowed this to closed rows alone;
// a closed day has no "no reader looks at it yet" excuse the way today does, so a retroactive
// correction should still land as soon as the due list reaches it.
func TestRollupDuePolicyDirtyAlwaysDueRegardlessOfAgeForClosedDays(t *testing.T) {
	now := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	freshButDirty := rollupStateRow{
		computedAt: sql.NullTime{Time: now.Add(-1 * time.Second), Valid: true},
		dirtySince: sql.NullTime{Time: now.Add(-1 * time.Second), Valid: true},
	}
	if due, _ := rollupDuePolicy(now, freshButDirty, false); !due {
		t.Errorf("closed, fresh but dirty: due=false, want true")
	}
}

// TestRollupDuePolicyTodayThrottleAppliesEvenWhenDirty pins L3 (disk-saturation audit 04-10-2026
// §3, "the throttle never applies") directly against rollupDuePolicy with an injected clock: a
// TODAY row that is fresh (inside max(60s, 10×duration_ms)) must NOT be due merely because it is
// conviction-dirty — before this fix, `due` for isToday included `st.dirtySince.Valid`
// unconditionally, which is exactly what let the busiest site's open day get rewritten back to
// back (measured: a 252s write re-marked dirty 4m17s later, nowhere near its ~42min throttle).
// Once the SAME row ages past the threshold, it must still be due — dirty_since does not need to
// be clear for the ordinary age-based due-ness to fire; it simply no longer SHORT-CIRCUITS it.
//
// MUTATION CHECK: reinstating `due = st.dirtySince.Valid || ...` for the isToday branch makes the
// first assertion below red (freshButDirty would wrongly report due=true).
func TestRollupDuePolicyTodayThrottleAppliesEvenWhenDirty(t *testing.T) {
	now := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)

	// 252s last write -> threshold max(60s, 2520s) = 2520s (42min). Dirtied 1s ago: far inside
	// the throttle.
	freshButDirty := rollupStateRow{
		computedAt: sql.NullTime{Time: now.Add(-90 * time.Second), Valid: true},
		durationMs: sql.NullInt64{Int64: 252_000, Valid: true},
		dirtySince: sql.NullTime{Time: now.Add(-1 * time.Second), Valid: true},
	}
	if due, _ := rollupDuePolicy(now, freshButDirty, true); due {
		t.Errorf("today, fresh (90s old, 2520s throttle) but dirty: due=true, want false — the throttle must hold even when conviction-dirty")
	}

	// Same row, now old enough to clear its OWN threshold (2520s) regardless of dirtySince —
	// due for the ordinary age reason, proving the fix does not also break genuine overdue-ness.
	overdueAndDirty := rollupStateRow{
		computedAt: sql.NullTime{Time: now.Add(-2600 * time.Second), Valid: true},
		durationMs: sql.NullInt64{Int64: 252_000, Valid: true},
		dirtySince: sql.NullTime{Time: now.Add(-1 * time.Second), Valid: true},
	}
	if due, _ := rollupDuePolicy(now, overdueAndDirty, true); !due {
		t.Errorf("today, 2600s old (2520s throttle) and dirty: due=false, want true — age alone must still trigger due-ness")
	}

	// A never-written today row must still be due regardless of dirty_since, same as always —
	// L3 only narrows the DIRTY short-circuit, not the never-written one.
	neverWrittenButDirty := rollupStateRow{dirtySince: sql.NullTime{Time: now, Valid: true}}
	if due, _ := rollupDuePolicy(now, neverWrittenButDirty, true); !due {
		t.Errorf("today, never written, dirty: due=false, want true")
	}
}

// TestBuildDueListTodayDirtyRowProcessedInTodayTierWithDayKindToday pins A6 (PULSE-182 fix-round
// w3) end to end against the real buildDueList: a site-day that is BOTH today's row AND dirty
// must appear in the due list ONCE, in the TODAY tier, with dayKind=DayKindToday — exactly what
// this file's own top comment on the tier constants has always said, which the code
// contradicted before this fix (it deferred every dirty row, including today's, to the dirty
// tier).
func TestBuildDueListTodayDirtyRowProcessedInTodayTierWithDayKindToday(t *testing.T) {
	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	ctx := context.Background()
	now := time.Now().UTC()
	day := now.Truncate(24 * time.Hour)
	dateStr := day.Format("2006-01-02")

	seedRollupEventInternal(t, c, site.ID, "a6-s1", "a6-v1", now.Add(-1*time.Hour))
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM rollup_state WHERE site_id = $1`, site.ID) })

	// Mark TODAY's own row dirty directly (simulating a conviction/reprocess landing on it).
	if _, err := c.DB().Exec(
		`INSERT INTO rollup_state (site_id, date, kind, dirty_since) VALUES ($1, $2::date, 'funnels', NOW())`,
		site.ID, dateStr,
	); err != nil {
		t.Fatalf("seed dirty today row: %v", err)
	}

	w := NewRollupWriter(c, time.Hour)
	due, _, err := w.buildDueList(ctx, now)
	if err != nil {
		t.Fatalf("buildDueList: %v", err)
	}

	// PULSE-182 lane contract, integration: buildDueList considers every candidate once PER
	// REGISTERED KIND, so a (site, date) can appear once per kind (each with its own row). This
	// test is about one kind's dirty-row interaction (the row seeded above is kind='funnels'), so
	// it filters to that kind before asserting a single match — the property under test holds per
	// kind, not for the (site, date) pair across every kind a test may have registered.
	var matches []rollupDueItem
	for _, it := range due {
		if it.siteID == site.ID && it.date == dateStr && it.kind == RollupKindFunnels {
			matches = append(matches, it)
		}
	}
	if len(matches) != 1 {
		t.Fatalf("today+dirty funnels site-day appears %d times in the due list, want exactly 1 (got %+v)", len(matches), matches)
	}
	if matches[0].tier != rollupTierToday {
		t.Errorf("tier = %d, want rollupTierToday (%d) — a today+dirty row must be processed in the TODAY tier", matches[0].tier, rollupTierToday)
	}
	if matches[0].dayKind != DayKindToday {
		t.Errorf("dayKind = %q, want %q", matches[0].dayKind, DayKindToday)
	}
}

func indexOfDueItem(due []rollupDueItem, siteID, date string) int {
	for i, it := range due {
		if it.siteID == siteID && it.date == date {
			return i
		}
	}
	return -1
}

// indexOfKindDueItem is indexOfDueItem narrowed to one KIND — needed once more than one
// registered kind can legitimately share a (site, date) in the due list (PULSE-182 lane
// contract), the same reason TestBuildDueListTodayDirtyRowProcessedInTodayTierWithDayKindToday
// filters by kind before asserting.
func indexOfKindDueItem(due []rollupDueItem, siteID, date string, kind RollupKind) int {
	for i, it := range due {
		if it.siteID == siteID && it.date == date && it.kind == kind {
			return i
		}
	}
	return -1
}

// TestBuildDueListOpenDayNotDueWhenDirtyButWithinThrottle pins L3 (disk-saturation audit
// 04-10-2026 §3, "the throttle never applies") end to end against the real buildDueList: a
// TODAY row that is fresh (inside its own max(60s, 10×duration_ms) throttle) and ALSO
// conviction-dirty must be ABSENT from the due list — the property
// TestRollupDuePolicyTodayThrottleAppliesEvenWhenDirty proves against rollupDuePolicy in
// isolation, reproduced here through real discovery, a real rollup_state row and the real sort,
// so a future change to buildDueList's own plumbing (not just the policy function) cannot
// silently regress it. Fixture mirrors the audit's own measurement: a 252s dashboard write,
// re-marked dirty moments later by a conviction.
func TestBuildDueListOpenDayNotDueWhenDirtyButWithinThrottle(t *testing.T) {
	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	ctx := context.Background()
	now := time.Now().UTC()
	day := now.Truncate(24 * time.Hour)
	dateStr := day.Format("2006-01-02")

	seedRollupEventInternal(t, c, site.ID, "l3-s1", "l3-v1", now.Add(-1*time.Hour))
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM rollup_state WHERE site_id = $1`, site.ID) })

	if _, err := c.DB().Exec(
		`INSERT INTO rollup_state (site_id, date, kind, computed_at, duration_ms, dirty_since)
		 VALUES ($1, $2::date, 'funnels', $3, 252000, $4)`,
		site.ID, dateStr, now.Add(-90*time.Second), now.Add(-1*time.Second),
	); err != nil {
		t.Fatalf("seed fresh-but-dirty today row: %v", err)
	}

	w := NewRollupWriter(c, time.Hour)
	due, _, err := w.buildDueList(ctx, now)
	if err != nil {
		t.Fatalf("buildDueList: %v", err)
	}

	if pos := indexOfKindDueItem(due, site.ID, dateStr, RollupKindFunnels); pos != -1 {
		t.Fatalf("funnels today row appeared in the due list (tier=%d, dayKind=%s) while still inside its own throttle, dirty or not — want absent", due[pos].tier, due[pos].dayKind)
	}
}

// TestSortRollupDueItemsOrdersJustClosedAheadOfEveryOtherTier pins L3's new tier directly
// against the sort: rollupTierJustClosed must sort before today, however overdue the today row
// is (including never-written's -Inf within), and before the dirty tier's own rank-0 row.
func TestSortRollupDueItemsOrdersJustClosedAheadOfEveryOtherTier(t *testing.T) {
	items := []rollupDueItem{
		{siteID: "closed-a", tier: rollupTierClosed, within: 0},
		{siteID: "dirty-a", date: "d1", tier: rollupTierDirty, within: 0, rrRank: 0},
		{siteID: "today-never-written", tier: rollupTierToday, within: math.Inf(-1)},
		{siteID: "just-closed-a", date: "y1", tier: rollupTierJustClosed},
	}
	sortRollupDueItems(items)

	wantOrder := []string{"just-closed-a", "today-never-written", "dirty-a", "closed-a"}
	for i, want := range wantOrder {
		if items[i].siteID != want {
			t.Errorf("position %d: got %q, want %q — full order: %+v", i, items[i].siteID, want, items)
		}
	}
}

// TestBuildDueListJustClosedDayPromotedAheadOfTodayUntilConfirmed pins L3's "just closed" tier
// end to end: yesterday's row with no write at all sorts ahead of today's OWN due row — proving
// the escalation actually wins a slot ahead of today, not merely that the tier constant exists.
// Once a write lands AT OR AFTER yesterday's own site-local end, the row falls back to the
// ordinary closed-day 30-minute rule — fresh, it then drops out of the due list entirely, proving
// the escalation is "get the first post-close write out fast," never "stay privileged forever."
func TestBuildDueListJustClosedDayPromotedAheadOfTodayUntilConfirmed(t *testing.T) {
	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	ctx := context.Background()
	now := time.Now().UTC()
	today := now.Truncate(24 * time.Hour)
	yesterday := today.AddDate(0, 0, -1)
	yesterdayStr := yesterday.Format("2006-01-02")
	todayStr := today.Format("2006-01-02")

	seedRollupEventInternal(t, c, site.ID, "jc-s1", "jc-v1", now.Add(-1*time.Hour))
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM rollup_state WHERE site_id = $1`, site.ID) })

	w := NewRollupWriter(c, time.Hour)
	due, _, err := w.buildDueList(ctx, now)
	if err != nil {
		t.Fatalf("buildDueList (unconfirmed): %v", err)
	}

	posJustClosed := indexOfKindDueItem(due, site.ID, yesterdayStr, RollupKindFunnels)
	posToday := indexOfKindDueItem(due, site.ID, todayStr, RollupKindFunnels)
	if posJustClosed == -1 {
		t.Fatalf("yesterday's never-written funnels row is absent from the due list, want present (due list: %+v)", due)
	}
	if posToday == -1 {
		t.Fatalf("today's never-written funnels row is absent from the due list, want present")
	}
	if due[posJustClosed].tier != rollupTierJustClosed {
		t.Errorf("yesterday's tier = %d, want rollupTierJustClosed (%d)", due[posJustClosed].tier, rollupTierJustClosed)
	}
	if posJustClosed > posToday {
		t.Errorf("just-closed row sorted at position %d, AFTER today's row at %d — want just-closed ahead of today", posJustClosed, posToday)
	}

	// Confirm yesterday with a write AT OR AFTER its own site-local end. Stamped at `now` (not
	// at the boundary itself) so the ordinary closed-day 30-minute-staleness test also reads it
	// as fresh — otherwise, if the real wall clock happens to be well past midnight when this
	// test runs, a write merely AT the boundary would already be >=30min stale and due again for
	// the ordinary reason, which would falsely look like the escalation never let go.
	if _, err := c.DB().Exec(
		`INSERT INTO rollup_state (site_id, date, kind, computed_at) VALUES ($1, $2::date, 'funnels', $3)
		 ON CONFLICT (site_id, date, kind) DO UPDATE SET computed_at = EXCLUDED.computed_at, dirty_since = NULL`,
		site.ID, yesterdayStr, now,
	); err != nil {
		t.Fatalf("plant confirming write: %v", err)
	}

	due2, _, err := w.buildDueList(ctx, now)
	if err != nil {
		t.Fatalf("buildDueList (confirmed): %v", err)
	}
	if pos := indexOfKindDueItem(due2, site.ID, yesterdayStr, RollupKindFunnels); pos != -1 {
		t.Errorf("yesterday's funnels row still in the due list after a confirming write made just now (fresh, 30min threshold not elapsed): %+v", due2[pos])
	}
}

// TestBuildDueListDirtyTierRoundRobinsAcrossSites pins A3 (PULSE-182 fix-round w3, MAJOR,
// reproduced live) end to end against the real buildDueList/sortRollupDueItems: one site's deep
// dirty backlog must not occupy every dirty-tier slot ahead of a second site's own, much smaller,
// backlog — round robin, not a global oldest-dirty_since-first drain of whichever site has the
// oldest single row.
func TestBuildDueListDirtyTierRoundRobinsAcrossSites(t *testing.T) {
	c := dbtesting.OpenDB(t)
	org := dbtesting.SeedOrg(t, c)
	siteA := dbtesting.SeedSite(t, c, org)
	siteB := dbtesting.SeedSite(t, c, org)
	ctx := context.Background()
	now := time.Now().UTC()

	// Both sites must be discoverable as "active" (discoverActiveSiteIDsForRollups) — a recent
	// pageview each, well inside the discovery window.
	seedRollupEventInternal(t, c, siteA.ID, "rr-a-live", "rr-a-live-v", now.Add(-1*time.Hour))
	seedRollupEventInternal(t, c, siteB.ID, "rr-b-live", "rr-b-live-v", now.Add(-1*time.Hour))
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM rollup_state WHERE site_id IN ($1, $2)`, siteA.ID, siteB.ID)
	})

	seedDirtyRollupState(t, c, siteA.ID, "2026-01-01", now.Add(-72*time.Hour))
	seedDirtyRollupState(t, c, siteA.ID, "2026-01-02", now.Add(-60*time.Hour))
	seedDirtyRollupState(t, c, siteA.ID, "2026-01-03", now.Add(-48*time.Hour))
	// Site B's ONLY dirty day is NEWER than every one of site A's three — a naive global
	// oldest-dirty_since-first order would drain the whole of A's backlog before B is ever
	// reached at all.
	seedDirtyRollupState(t, c, siteB.ID, "2026-02-01", now.Add(-24*time.Hour))

	w := NewRollupWriter(c, time.Hour)
	due, _, err := w.buildDueList(ctx, now)
	if err != nil {
		t.Fatalf("buildDueList: %v", err)
	}
	var order []rollupDueItem
	for _, it := range due {
		if it.tier == rollupTierDirty {
			order = append(order, it)
		}
	}

	posA1 := indexOfDueItem(order, siteA.ID, "2026-01-01")
	posA2 := indexOfDueItem(order, siteA.ID, "2026-01-02")
	posA3 := indexOfDueItem(order, siteA.ID, "2026-01-03")
	posB1 := indexOfDueItem(order, siteB.ID, "2026-02-01")
	if posA1 == -1 || posA2 == -1 || posA3 == -1 || posB1 == -1 {
		t.Fatalf("missing an expected dirty-tier row: A1=%d A2=%d A3=%d B1=%d, full order=%+v", posA1, posA2, posA3, posB1, order)
	}
	if posB1 > posA2 {
		t.Errorf("site B's only dirty day sorted at position %d, AFTER site A's 2nd-oldest day (position %d) — one site's backlog starved the other's correction", posB1, posA2)
	}
	if posB1 > posA3 {
		t.Errorf("site B's only dirty day sorted at position %d, AFTER site A's 3rd-oldest day (position %d)", posB1, posA3)
	}
	if !(posA1 < posA2 && posA2 < posA3) {
		t.Errorf("site A's own three dirty days are not oldest-first: A1=%d A2=%d A3=%d", posA1, posA2, posA3)
	}
}

// TestRollupWriterIgnoresRowsOfARetiredKind: when a kind's writer is unregistered (the visits
// kind, retired with visit_rollup on 09/10-10-2026, and the dashboard kind, retired with
// dashboard_daily in PUL-17 Phase 2) its rollup_state rows stay behind until a migration deletes
// them. A leftover DIRTY row must be invisible to the writer: not due (it would
// fail WriteKindRollupForDay as an unregistered kind on every pass, counted each time on
// pulse_rollup_write_failures_total), and not the age pulse_rollup_oldest_dirty_seconds reports (it
// would never clear). A registered kind's dirty row beside it is still due.
func TestRollupWriterIgnoresRowsOfARetiredKind(t *testing.T) {
	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	ctx := context.Background()
	now := time.Now().UTC()
	seedRollupEventInternal(t, c, site.ID, "retired-kind-live", "retired-kind-live-v", now.Add(-1*time.Hour))
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM rollup_state WHERE site_id = $1`, site.ID) })

	retiredSince := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC) // older than any row a sibling test leaves
	for _, kind := range []string{"visits", "dashboard"} {
		if _, err := c.DB().Exec(`INSERT INTO rollup_state (site_id, date, kind, computed_at, dirty_since)
			VALUES ($1, '2026-01-05'::date, $3, $2, $2)`, site.ID, retiredSince, kind); err != nil {
			t.Fatalf("seed retired-kind row (%s): %v", kind, err)
		}
	}
	seedDirtyRollupState(t, c, site.ID, "2026-01-06", now.Add(-time.Hour))

	due, _, err := NewRollupWriter(c, time.Hour).buildDueList(ctx, now)
	if err != nil {
		t.Fatalf("buildDueList: %v", err)
	}
	var registered, retired int
	for _, it := range due {
		if it.siteID != site.ID {
			continue
		}
		switch {
		case it.kind == "visits" || it.kind == "dashboard":
			retired++
		case it.kind == RollupKindFunnels && it.date == "2026-01-06":
			registered++
		}
	}
	if retired != 0 || registered != 1 {
		t.Errorf("due list: %d row(s) of the retired kind, %d of the registered one; want 0 and 1", retired, registered)
	}

	oldest, err := oldestDirtySeconds(ctx, c, now)
	if err != nil {
		t.Fatalf("oldestDirtySeconds: %v", err)
	}
	if oldest >= now.Sub(retiredSince).Seconds() {
		t.Errorf("oldest dirty age %.0f s is the retired kind's row (%.0f s); it must not count", oldest, now.Sub(retiredSince).Seconds())
	}
}

func seedDirtyRollupState(t *testing.T, c *database.Client, siteID, date string, dirtySince time.Time) {
	t.Helper()
	_, err := c.DB().Exec(
		`INSERT INTO rollup_state (site_id, date, kind, dirty_since) VALUES ($1, $2::date, 'funnels', $3)
		 ON CONFLICT (site_id, date, kind) DO UPDATE SET dirty_since = EXCLUDED.dirty_since`,
		siteID, date, dirtySince,
	)
	if err != nil {
		t.Fatalf("seed dirty rollup_state: %v", err)
	}
}

// TestWriteKindRollupForDayOverridesAnInheritedLowStatementTimeoutBeforeTheLock pins A1 (PULSE-182
// fix-round w3, BLOCKER, reproduced live): the resource bounds (statement_timeout, lock_timeout)
// must be SET LOCAL BEFORE the advisory lock is taken — not after — so a waiter's own budget,
// not whatever its pooled connection happened to inherit, governs how long it waits for the lock.
//
// Reproduced directly against a connection whose SESSION-level statement_timeout is '1s'
// (standing in for client.go:70's 15s, shortened so the test does not need to wait 15s to fail
// against the unfixed code) — a dedicated, SINGLE-connection *database.Client
// (SetMaxOpenConns(1)) guarantees WriteKindRollupForDay's own BeginTx reuses THAT exact physical
// connection, since no other one exists in its pool to hand out instead. A separate connection
// holds the identical lock for ~2.5s — comfortably longer than the inherited 1s. Before the fix
// (lock first, SET LOCAL after), the lock-acquiring statement itself would have inherited the 1s
// timeout and errored mid-wait; after the fix, WriteKindRollupForDay's own 180s/150s budgets are set
// before the lock is even attempted, so the wait succeeds.
func TestWriteKindRollupForDayOverridesAnInheritedLowStatementTimeoutBeforeTheLock(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping integration test")
	}
	sharedC := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, sharedC, dbtesting.SeedOrg(t, sharedC))
	// * W3 review minor: this test seeds against time.Now(), so it must create
	// * ITS OWN monthly partition rather than depending on one some other test
	// * or migration happened to leave behind — the same reasoning
	// * rollups_test.go's ensurePartitions/create_monthly_partition(0) calls
	// * give every other now()-based fixture in this package. Run on the first
	// * day of a month with no partition yet, seedRollupEventInternal's own
	// * INSERT would fail with "no partition of relation events found for row"
	// * instead of this test's actual assertion.
	if _, err := sharedC.DB().Exec(`SELECT create_monthly_partition($1)`, 0); err != nil {
		t.Fatalf("create events partition: %v", err)
	}
	ctx := context.Background()
	day := time.Now().UTC().Truncate(24 * time.Hour)
	dateStr := day.Format("2006-01-02")
	start, end := day, day.AddDate(0, 0, 1)

	seedRollupEventInternal(t, sharedC, site.ID, "lt-s1", "lt-v1", day.Add(9*time.Hour))
	t.Cleanup(func() {
		_, _ = sharedC.DB().Exec(`DELETE FROM rollup_state WHERE site_id = $1`, site.ID)
	})

	waiterDB, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatalf("open waiter db: %v", err)
	}
	defer waiterDB.Close()
	waiterDB.SetMaxOpenConns(1)
	if _, err := waiterDB.Exec(`SET statement_timeout = '1s'`); err != nil {
		t.Fatalf("set waiter session statement_timeout: %v", err)
	}
	waiterClient := database.NewClientFromDB(waiterDB)

	holderConn, err := sharedC.DB().Conn(ctx)
	if err != nil {
		t.Fatalf("holder conn: %v", err)
	}
	defer holderConn.Close()
	holderTx, err := holderConn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("holder begin: %v", err)
	}
	lockKey := lockKeyForKind(RollupKindFunnels, site.ID, dateStr)
	if _, err := holderTx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, lockKey); err != nil {
		t.Fatalf("holder lock: %v", err)
	}

	released := make(chan struct{})
	go func() {
		time.Sleep(2500 * time.Millisecond)
		_ = holderTx.Commit()
		close(released)
	}()

	_, writeErr := WriteKindRollupForDay(ctx, waiterClient, RollupKindFunnels, site.ID, start, end, DayKindToday)
	<-released
	if writeErr != nil {
		t.Fatalf("WriteKindRollupForDay on a connection with an inherited 1s statement_timeout, waiting ~2.5s for a contended lock: %v — the lock must be taken AFTER SET LOCAL statement_timeout/lock_timeout, not before, so the write's own budget governs the wait", writeErr)
	}
}

// TestSecondRollupKindRegistersWritesDirtyMarksAndLocksIndependently pins C (PULSE-182 lane
// contract): a second kind registered alongside 'funnels' (a) gets its own rows written by its
// own registered writer, for the SAME site-day, (b) is marked dirty by MarkRollupsDirtyForRange
// just like 'funnels' is, and (c) takes a DISTINCT advisory lock — proven by holding the fake
// kind's lock and showing a concurrent 'funnels' write for the IDENTICAL site-day is not
// blocked by it.
func TestSecondRollupKindRegistersWritesDirtyMarksAndLocksIndependently(t *testing.T) {
	const fakeKind RollupKind = "fake-w3-test-kind"
	var fakeWrites []string
	RegisterRollupKind(fakeKind, func(ctx context.Context, tx *sql.Tx, siteID string, dayStart, dayEnd time.Time) error {
		fakeWrites = append(fakeWrites, siteID+"/"+dayStart.Format("2006-01-02"))
		return nil
	})
	t.Cleanup(func() {
		delete(rollupKindRegistry, fakeKind)
		for i, k := range rollupKindOrder {
			if k == fakeKind {
				rollupKindOrder = append(rollupKindOrder[:i], rollupKindOrder[i+1:]...)
				break
			}
		}
	})

	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	ctx := context.Background()
	day := time.Now().UTC().Truncate(24 * time.Hour)
	dateStr := day.Format("2006-01-02")
	start, end := day, day.AddDate(0, 0, 1)
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM rollup_state WHERE site_id = $1`, site.ID)
	})

	// (a) both kinds written for the SAME site-day.
	if _, err := WriteKindRollupForDay(ctx, c, RollupKindFunnels, site.ID, start, end, DayKindToday); err != nil {
		t.Fatalf("WriteKindRollupForDay(funnels): %v", err)
	}
	if _, err := WriteKindRollupForDay(ctx, c, fakeKind, site.ID, start, end, DayKindToday); err != nil {
		t.Fatalf("WriteKindRollupForDay(fake): %v", err)
	}
	if len(fakeWrites) != 1 || fakeWrites[0] != site.ID+"/"+dateStr {
		t.Errorf("fake kind's writer called %v, want exactly one call for %s/%s", fakeWrites, site.ID, dateStr)
	}

	var kinds []string
	rows, err := c.DB().Query(`SELECT kind FROM rollup_state WHERE site_id = $1 AND date = $2::date ORDER BY kind`, site.ID, dateStr)
	if err != nil {
		t.Fatalf("read rollup_state kinds: %v", err)
	}
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			t.Fatalf("scan: %v", err)
		}
		kinds = append(kinds, k)
	}
	rows.Close()
	wantKinds := []string{"funnels", string(fakeKind)}
	sort.Strings(wantKinds)
	if !reflect.DeepEqual(kinds, wantKinds) {
		t.Fatalf("rollup_state kinds for this site-day = %v, want %v — both kinds must write their OWN row", kinds, wantKinds)
	}

	// (b) dirty marks for BOTH kinds.
	if err := MarkRollupsDirtyForRange(ctx, c, site.ID, day, day); err != nil {
		t.Fatalf("MarkRollupsDirtyForRange: %v", err)
	}
	for _, k := range []string{"funnels", string(fakeKind)} {
		var dirty sql.NullTime
		if err := c.DB().QueryRow(
			`SELECT dirty_since FROM rollup_state WHERE site_id = $1 AND date = $2::date AND kind = $3`,
			site.ID, dateStr, k,
		).Scan(&dirty); err != nil {
			t.Fatalf("read dirty_since[%s]: %v", k, err)
		}
		if !dirty.Valid {
			t.Errorf("kind=%s: dirty_since not set after MarkRollupsDirtyForRange — every registered kind must be marked", k)
		}
	}

	// (c) separate locks. First the key itself must differ...
	dashKey := lockKeyForKind(RollupKindFunnels, site.ID, dateStr)
	fakeKeyStr := lockKeyForKind(fakeKind, site.ID, dateStr)
	if dashKey == fakeKeyStr {
		t.Fatalf("lockKeyForKind produced the SAME key for two different kinds: %q", dashKey)
	}
	// ...then prove it concretely: holding the FAKE kind's lock must not block a concurrent
	// 'funnels' write for the IDENTICAL site-day.
	holderConn, err := c.DB().Conn(ctx)
	if err != nil {
		t.Fatalf("holder conn: %v", err)
	}
	defer holderConn.Close()
	holderTx, err := holderConn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("holder begin: %v", err)
	}
	defer func() { _ = holderTx.Rollback() }()
	if _, err := holderTx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, fakeKeyStr); err != nil {
		t.Fatalf("holder lock (fake kind): %v", err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := WriteKindRollupForDay(ctx, c, RollupKindFunnels, site.ID, start, end, DayKindToday)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("WriteKindRollupForDay(funnels) while the FAKE kind's lock was held: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("WriteKindRollupForDay(funnels) blocked for 5s while only the FAKE kind's lock was held — the two kinds are sharing a lock key")
	}
}

// TestProcessDueListNeverExceedsRollupMaxConcurrentWriters pins B5: the writer loop holds at most
// rollupMaxConcurrentWriters POOLED CONNECTIONS (one per in-flight WriteKindRollupForDay call,
// since that is the one function that opens a *sql.Tx) at once.
//
// PROOF BY CONSTRUCTION (cited, not only tested): processDueList's semaphore channel
// (rollup_writer.go) is sized exactly rollupMaxConcurrentWriters, and every goroutine it starts
// acquires a slot (`sem <- struct{}{}`) BEFORE calling WriteKindRollupForDay and releases it
// (`<-sem`, deferred) only once that call returns — a channel of capacity N can structurally never
// be held by more than N goroutines at once, so at most N WriteKindRollupForDay calls, and
// therefore at most N checked-out pooled connections, can be in flight at any instant.
//
// This test is the empirical half: a due list with MORE items than rollupMaxConcurrentWriters, a
// fake registered kind whose writer sleeps just long enough to force real overlap between
// goroutines, counting concurrent entries with an atomic — proving the bound holds against the
// REAL goroutine scheduler and the REAL connection pool, not only against the semaphore's own
// capacity.
func TestProcessDueListNeverExceedsRollupMaxConcurrentWriters(t *testing.T) {
	const fakeKind RollupKind = "fake-w3-concurrency-kind"
	var current, maxSeen int64
	RegisterRollupKind(fakeKind, func(ctx context.Context, tx *sql.Tx, siteID string, dayStart, dayEnd time.Time) error {
		n := atomic.AddInt64(&current, 1)
		for {
			m := atomic.LoadInt64(&maxSeen)
			if n <= m || atomic.CompareAndSwapInt64(&maxSeen, m, n) {
				break
			}
		}
		time.Sleep(150 * time.Millisecond)
		atomic.AddInt64(&current, -1)
		return nil
	})
	t.Cleanup(func() {
		delete(rollupKindRegistry, fakeKind)
		for i, k := range rollupKindOrder {
			if k == fakeKind {
				rollupKindOrder = append(rollupKindOrder[:i], rollupKindOrder[i+1:]...)
				break
			}
		}
	})

	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM rollup_state WHERE site_id = $1`, site.ID) })

	w := NewRollupWriter(c, time.Hour)
	ctx := context.Background()
	now := time.Now().UTC()

	// Six synthetic due items — three times rollupMaxConcurrentWriters — all on the fake kind, on
	// SIX DISTINCT dates so no two share an advisory lock (which would serialize them for an
	// unrelated reason and mask what this test exists to catch).
	var due []rollupDueItem
	for i := 0; i < 6; i++ {
		day := now.AddDate(0, 0, -i-30)
		due = append(due, rollupDueItem{
			siteID: site.ID, date: day.Format("2006-01-02"), kind: fakeKind,
			startDate: day, endDate: day.AddDate(0, 0, 1),
			dayKind: DayKindBackfill, tier: rollupTierClosed,
		})
	}

	w.processDueList(ctx, due, now)

	if got := atomic.LoadInt64(&maxSeen); got > rollupMaxConcurrentWriters {
		t.Errorf("observed %d concurrent fake-kind writes, want <= rollupMaxConcurrentWriters (%d)", got, rollupMaxConcurrentWriters)
	}
	if got := atomic.LoadInt64(&maxSeen); got < 2 {
		t.Errorf("observed only %d concurrent write(s) — the test did not actually force overlap, so it cannot be trusted to have caught a violation of the cap", got)
	}
}

// TestProcessDueListWaitsForInFlightWriteBeforeReturning pins the premise behind the
// rollupTierJustClosed doc comment's worst-case claim (disk-saturation audit 04-10-2026, code-
// review correction): a pass's worst-case staleness for the just-closed tier is NOT simply
// rollupPassStartBudget, because processDueList's wg.Wait() does not let the CALLER (RunOnce,
// and so the next tick of Start()'s strictly-sequential loop) proceed until every write STARTED
// in this pass has finished — however long that takes. A single slow registered write, started
// well within the budget, must still hold up processDueList's return past the time the write
// itself takes; if a future change made processDueList return early (fire-and-forget, or only
// waiting on writes that beat the start budget), this test would go green on a wall-clock that
// no longer reflects the slow write, silently making the OLD, now-wrong "bounded by 45s" comment
// true again and the corrected one false.
func TestProcessDueListWaitsForInFlightWriteBeforeReturning(t *testing.T) {
	const fakeKind RollupKind = "fake-w3-blocks-until-done-kind"
	const sleepFor = 300 * time.Millisecond
	RegisterRollupKind(fakeKind, func(ctx context.Context, tx *sql.Tx, siteID string, dayStart, dayEnd time.Time) error {
		time.Sleep(sleepFor)
		return nil
	})
	t.Cleanup(func() {
		delete(rollupKindRegistry, fakeKind)
		for i, k := range rollupKindOrder {
			if k == fakeKind {
				rollupKindOrder = append(rollupKindOrder[:i], rollupKindOrder[i+1:]...)
				break
			}
		}
	})

	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM rollup_state WHERE site_id = $1`, site.ID) })

	w := NewRollupWriter(c, time.Hour)
	ctx := context.Background()
	now := time.Now().UTC()
	day := now.AddDate(0, 0, -50)

	due := []rollupDueItem{{
		siteID: site.ID, date: day.Format("2006-01-02"), kind: fakeKind,
		startDate: day, endDate: day.AddDate(0, 0, 1),
		dayKind: DayKindBackfill, tier: rollupTierClosed,
	}}

	start := time.Now()
	w.processDueList(ctx, due, now)
	elapsed := time.Since(start)

	// Generous margin below sleepFor so normal scheduling jitter cannot flake this red — the
	// claim being pinned is "did NOT return early", not a precise duration.
	if elapsed < sleepFor-50*time.Millisecond {
		t.Errorf("processDueList returned after %s, want >= ~%s (it must block on wg.Wait() for the write it started, not return once the write is merely underway)", elapsed, sleepFor)
	}
}

// countingLogHandler is a minimal slog.Handler that counts records whose message equals `want` —
// used below because the signal this test needs (did processDueList even ATTEMPT to start a
// write for an item) is not observable through the registered kind writer's own closure: once
// ctx is already done, WriteKindRollupForDay fails at its own BeginTx(ctx) before ever reaching
// the registered writer, identically whether processDueList started that attempt zero or several
// times over — so the closure's own invocation count is 0 either way and cannot distinguish
// "fixed" from "unfixed". What DOES distinguish them is how many "write failed" log records
// processDueList's per-item goroutine emits: one per item it actually started (and which then
// failed at BeginTx), which is 0 with the ctx.Err() check and len(due) without it.
type countingLogHandler struct {
	want string
	n    *int64
}

func (h countingLogHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h countingLogHandler) Handle(_ context.Context, r slog.Record) error {
	if r.Message == h.want {
		atomic.AddInt64(h.n, 1)
	}
	return nil
}
func (h countingLogHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h countingLogHandler) WithGroup(string) slog.Handler      { return h }

// TestProcessDueListStopsStartingWritesWhenContextIsDone pins the W3 review minor added at
// PULSE-182 integration: processDueList must stop STARTING new writes once ctx is done, the same
// way it already stops once the pass start-budget is spent — checked FIRST, since a done ctx
// makes the budget moot and every write started after that point is doomed to fail on its own
// first DB call anyway (every WriteKindRollupForDay statement is ctx-scoped).
//
// Pre-cancels ctx BEFORE calling processDueList at all, so the very first iteration of the loop
// must see it done and start NOTHING — the sharpest, least timing-dependent version of this
// property: no sleep, no race between a goroutine starting and the cancel landing. The fake kind
// here is never actually registered to prove anything about ITS OWN invocation count (see
// countingLogHandler's doc comment for why that signal is unusable here) — it exists only so the
// due items name a real, lock-table-compatible kind string for WriteKindRollupForDay's lock key.
func TestProcessDueListStopsStartingWritesWhenContextIsDone(t *testing.T) {
	const fakeKind RollupKind = "fake-w3-ctx-done-kind"
	RegisterRollupKind(fakeKind, func(ctx context.Context, tx *sql.Tx, siteID string, dayStart, dayEnd time.Time) error {
		return nil
	})
	t.Cleanup(func() {
		delete(rollupKindRegistry, fakeKind)
		for i, k := range rollupKindOrder {
			if k == fakeKind {
				rollupKindOrder = append(rollupKindOrder[:i], rollupKindOrder[i+1:]...)
				break
			}
		}
	})

	var writeFailedCount int64
	prevLogger := slog.Default()
	slog.SetDefault(slog.New(countingLogHandler{want: "rollup writer: write failed", n: &writeFailedCount}))
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM rollup_state WHERE site_id = $1`, site.ID) })

	w := NewRollupWriter(c, time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // done BEFORE processDueList ever runs
	now := time.Now().UTC()

	var due []rollupDueItem
	for i := 0; i < 3; i++ {
		day := now.AddDate(0, 0, -i-40)
		due = append(due, rollupDueItem{
			siteID: site.ID, date: day.Format("2006-01-02"), kind: fakeKind,
			startDate: day, endDate: day.AddDate(0, 0, 1),
			dayKind: DayKindBackfill, tier: rollupTierClosed,
		})
	}

	w.processDueList(ctx, due, now)

	if got := atomic.LoadInt64(&writeFailedCount); got != 0 {
		t.Errorf("processDueList attempted %d write(s) with an already-done context (observed via %d \"write failed\" log records), want 0 attempts", got, got)
	}
}

// TestMarkRollupsDirtyForRangeKeepsTheOldestMark pins A3's other half (PULSE-182 fix-round w3,
// MAJOR, reproduced live): a SECOND MarkRollupsDirtyForRange call over a day already marked dirty
// must NOT reset dirty_since to NOW() — it must keep the ORIGINAL mark, so a caller that fires
// more than once over the same window (the caller analysis in the w3 report) cannot keep an old
// backlog looking perpetually fresh to the due-list's age-ordering or to
// pulse_rollup_oldest_dirty_seconds.
func TestMarkRollupsDirtyForRangeKeepsTheOldestMark(t *testing.T) {
	c := dbtesting.OpenDB(t)
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c))
	ctx := context.Background()
	day := time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC)
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM rollup_state WHERE site_id = $1`, site.ID) })

	if err := MarkRollupsDirtyForRange(ctx, c, site.ID, day, day); err != nil {
		t.Fatalf("MarkRollupsDirtyForRange (first): %v", err)
	}
	first := readDirtySince(t, c, site.ID, "2026-01-15")
	if !first.Valid {
		t.Fatalf("precondition: dirty_since not set after the first call")
	}

	time.Sleep(50 * time.Millisecond) // a real, measurable gap a re-stamp would show up as

	if err := MarkRollupsDirtyForRange(ctx, c, site.ID, day, day); err != nil {
		t.Fatalf("MarkRollupsDirtyForRange (second): %v", err)
	}
	second := readDirtySince(t, c, site.ID, "2026-01-15")
	if !second.Time.Equal(first.Time) {
		t.Errorf("dirty_since changed from %v to %v across a SECOND call over an already-dirty day — a repeat call must keep the OLDEST mark, not refresh it to NOW()", first.Time, second.Time)
	}
}
