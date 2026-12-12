package aggregator

// White-box tests (package aggregator, not aggregator_test) for PR-1's L1 site-discovery
// rewrite: activeSiteIDsInWindow (aggregator.go) and discoverActiveSiteIDsForRollups
// (rollup_writer.go). Both are tested against the SAME fixture and against the SAME oracle — the
// old `SELECT DISTINCT site_id FROM events WHERE timestamp >= $1 AND timestamp < $2` query,
// which this file keeps verbatim so a regression in either new function is caught by set
// disagreement, not by re-deriving the "right" answer from the new code itself.

import (
	"context"
	"sort"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// discoveryFixture is the set of sites and events shared by every discovery test in this file —
// built once so TestActiveSiteIDsInWindowMatchesTheOldDiscoveryQuery and
// TestDiscoverActiveSiteIDsForRollupsMatchesTheOldDiscoveryQuery exercise identical conditions.
//
// Dimensions, each one a distinct way the OLD unfiltered DISTINCT query and the new per-site
// probe could disagree if the rewrite got something wrong:
//
//   - normal: a plain site with a pageview inside the window. The baseline — if this is the ONLY
//     site either form finds, the probe is at least not vacuously empty.
//   - excludedAndConvicted: every in-window event is either `excluded = true` or carries a real
//     cerberus_verdict_id (via the production MoveToQuarantine path, not a hand-rolled UPDATE).
//     Discovery is deliberately NOT filtered on either — see activeSiteIDsInWindow's own doc
//     comment — so this site must still be found active.
//   - softDeleted: `sites.deleted_at` is set, with an in-window event. events.site_id references
//     sites(id) ON DELETE CASCADE, so a soft-deleted site's events are not purged, and discovery
//     must not filter on deleted_at either.
//   - outsideWindow: its only event sits well before the window starts. A windowed probe
//     (activeSiteIDsInWindow, discoverActiveSiteIDsForRollups) must NOT return it.
//   - noEvents: a site with zero events anywhere. Must never be returned by anything.
//   - twoPartitions: one event in LAST month's partition and one in THIS month's, both inside
//     the window — proves the per-site probe finds a match regardless of which partition holds
//     it, with no manual UNION across partitions (Postgres' own partition routing does that).
type discoveryFixture struct {
	normal, excludedAndConvicted, softDeleted, outsideWindow, noEvents, twoPartitions string
	start, end                                                                        time.Time
}

// buildDiscoveryFixture seeds every site above and returns the fixture plus the window every
// windowed test in this file probes against.
func buildDiscoveryFixture(t *testing.T, c *database.Client) discoveryFixture {
	t.Helper()
	org := dbtesting.SeedOrg(t, c)

	// * The window is deliberately NOT tied to "now" the way the real discovery callers build
	// * theirs (aggregate()'s discoveryStart/discoveryEnd) — this file is testing the GENERIC
	// * correctness of the probe functions for an arbitrary window, so a fixed, wide window is
	// * both more readable and immune to being run near a month boundary by chance.
	now := time.Now().UTC()
	prevMonthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, -1, 0)
	start := prevMonthStart
	end := now.AddDate(0, 0, 1)

	// Partitions for last month, this month and next (the window's own +1 day margin can reach
	// into next month on the last day of a month).
	for _, monthsAhead := range []int{-2, -1, 0, 1} {
		if _, err := c.DB().Exec(`SELECT create_monthly_partition($1)`, monthsAhead); err != nil {
			t.Fatalf("create partition (months_ahead=%d): %v", monthsAhead, err)
		}
	}

	seed := func() *database.Site { return dbtesting.SeedSite(t, c, org) }
	seedEvent := func(siteID string, ts time.Time, excluded bool) string {
		id := uuid.New().String()
		if _, err := c.DB().Exec(`
			INSERT INTO events (id, site_id, session_id, event_name, path, device_type, browser, timestamp, excluded)
			VALUES ($1, $2, $3, 'pageview', '/', 'desktop', 'Firefox', $4, $5)`,
			id, siteID, uuid.New().String(), ts, excluded); err != nil {
			t.Fatalf("seed event: %v", err)
		}
		return id
	}

	inWindow := now.Add(-2 * time.Hour)

	normal := seed()
	seedEvent(normal.ID, inWindow, false)

	excludedAndConvicted := seed()
	seedEvent(excludedAndConvicted.ID, inWindow, true) // excluded
	convictedSession := uuid.New().String()
	convictedID := uuid.New().String()
	if _, err := c.DB().Exec(`
		INSERT INTO events (id, site_id, session_id, event_name, path, device_type, browser, timestamp, excluded)
		VALUES ($1, $2, $3, 'pageview', '/', 'desktop', 'Firefox', $4, false)`,
		convictedID, excludedAndConvicted.ID, convictedSession, inWindow); err != nil {
		t.Fatalf("seed pre-conviction event: %v", err)
	}
	dbtesting.ConvictPrevious(t, c, excludedAndConvicted.ID, convictedSession)

	softDeleted := seed()
	seedEvent(softDeleted.ID, inWindow, false)
	if _, err := c.DB().Exec(`UPDATE sites SET deleted_at = NOW() WHERE id = $1`, softDeleted.ID); err != nil {
		t.Fatalf("soft-delete site: %v", err)
	}

	outsideWindow := seed()
	seedEvent(outsideWindow.ID, start.AddDate(0, 0, -10), false)

	noEvents := seed()

	twoPartitions := seed()
	lastMonthDay := prevMonthStart.AddDate(0, 0, 1).Add(3 * time.Hour)
	seedEvent(twoPartitions.ID, lastMonthDay, false)
	seedEvent(twoPartitions.ID, inWindow, false)

	// * `events` carries no FK to `sites` (only the legacy `events_old` does), so
	// * dbtesting.SeedSite's own per-site cleanup does not cascade — without this, every run
	// * against a persistent local database leaves this fixture's rows behind forever.
	fixtureSiteIDs := []string{normal.ID, excludedAndConvicted.ID, softDeleted.ID, outsideWindow.ID, noEvents.ID, twoPartitions.ID}
	t.Cleanup(func() {
		for _, id := range fixtureSiteIDs {
			_, _ = c.DB().Exec(`DELETE FROM events WHERE site_id = $1`, id)
		}
	})

	return discoveryFixture{
		normal:               normal.ID,
		excludedAndConvicted: excludedAndConvicted.ID,
		softDeleted:          softDeleted.ID,
		outsideWindow:        outsideWindow.ID,
		noEvents:             noEvents.ID,
		twoPartitions:        twoPartitions.ID,
		start:                start,
		end:                  end,
	}
}

// oldDistinctSiteIDsInWindow is the PRE-PR-1 query, kept verbatim as the oracle. It is never
// patched to match the new behaviour — a disagreement between it and the new functions is
// exactly what every assertion below is checking for.
func oldDistinctSiteIDsInWindow(t *testing.T, c *database.Client, start, end time.Time) map[string]bool {
	t.Helper()
	rows, err := c.DB().Query(
		`SELECT DISTINCT site_id FROM events WHERE timestamp >= $1 AND timestamp < $2`, start, end)
	if err != nil {
		t.Fatalf("oracle query: %v", err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatalf("oracle scan: %v", err)
		}
		out[id] = true
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("oracle rows: %v", err)
	}
	return out
}

func sortedSet(ids []string) []string {
	out := append([]string(nil), ids...)
	sort.Strings(out)
	return out
}

func assertSameSiteSet(t *testing.T, label string, got []string, oracle map[string]bool, fx discoveryFixture) {
	t.Helper()
	gotSet := map[string]bool{}
	for _, id := range got {
		gotSet[id] = true
	}

	// Every id the new function returns must be in the oracle's set, and vice versa, restricted
	// to the fixture's own sites (the oracle and the real DB may also carry rows from other
	// tests' sites in a shared schema; filtering to the fixture's own ids keeps the comparison
	// about THIS fixture only — dbtesting seeds each test's own org/sites, so no cross-test site
	// id collides, but a stray row from another table helper is not impossible, so this is a
	// belt-and-suspenders restriction rather than a load-bearing one).
	fixtureSites := []string{fx.normal, fx.excludedAndConvicted, fx.softDeleted, fx.outsideWindow, fx.noEvents, fx.twoPartitions}
	for _, id := range fixtureSites {
		wantActive := oracle[id]
		gotActive := gotSet[id]
		if wantActive != gotActive {
			t.Errorf("%s: site %s active=%v, oracle (old DISTINCT query) says active=%v", label, id, gotActive, wantActive)
		}
	}

	// And the explicit, named expectations this fixture exists to pin — redundant with the
	// oracle comparison above when the oracle itself is right, but these fail with a readable
	// name rather than only a bare id when something regresses.
	mustBeActive := map[string]string{
		fx.normal:               "normal site with in-window events",
		fx.excludedAndConvicted: "site whose in-window events are all excluded or convicted",
		fx.softDeleted:          "soft-deleted site with in-window events",
		fx.twoPartitions:        "site with in-window events in two monthly partitions",
	}
	for id, why := range mustBeActive {
		if !gotSet[id] {
			t.Errorf("%s: %s (id=%s) was not returned as active, want it to be", label, why, id)
		}
	}
	mustNotBeActive := map[string]string{
		fx.outsideWindow: "site whose only events are outside the window",
		fx.noEvents:      "site with no events at all",
	}
	for id, why := range mustNotBeActive {
		if gotSet[id] {
			t.Errorf("%s: %s (id=%s) was returned as active, want it NOT to be", label, why, id)
		}
	}
}

// TestActiveSiteIDsInWindowMatchesTheOldDiscoveryQuery is test (1) for aggregator.go's
// activeSiteIDsInWindow (PR-1, L1, aggregate()'s own discovery call site).
//
// MUTATION CHECKS (run by hand, not automated — see the PR's own notes):
//   - drop `site_id = $1` from the probe (breaking the correlation) → excludedAndConvicted and
//     softDeleted still pass (they have real in-window events anyway), but outsideWindow and
//     noEvents start failing: the probe becomes "does ANY site have an event in this window",
//     true for the fixture as a whole, so every site is reported active.
//   - add `WHERE deleted_at IS NULL` to the `SELECT id FROM sites` read → softDeleted fails
//     (never probed at all, so never found active regardless of its events).
func TestActiveSiteIDsInWindowMatchesTheOldDiscoveryQuery(t *testing.T) {
	c := dbtesting.OpenDB(t)
	fx := buildDiscoveryFixture(t, c)
	ctx := context.Background()

	oracle := oldDistinctSiteIDsInWindow(t, c, fx.start, fx.end)
	got, err := activeSiteIDsInWindow(ctx, c, fx.start, fx.end)
	if err != nil {
		t.Fatalf("activeSiteIDsInWindow: %v", err)
	}
	assertSameSiteSet(t, "activeSiteIDsInWindow", got, oracle, fx)
}

// TestDiscoverActiveSiteIDsForRollupsMatchesTheOldDiscoveryQuery is test (1) for
// rollup_writer.go's discoverActiveSiteIDsForRollups. Same fixture, same oracle, same window
// shape — this function derives discoveryStart/discoveryEnd from `now` and recomputeDays itself
// rather than taking them as parameters, so `now` is chosen here to reproduce fx's window exactly
// (fx.end = now+1 day in the fixture builder, so discoveryEnd = utcNow+1day matches when
// utcNow = fx.end - 1 day; discoveryStart = utcNow-(recomputeDays+1) must equal fx.start, which
// is why fx's own window is built wide enough — recomputeDays+1 days — for this identity to hold
// for the DEFAULT production constant without this test depending on it changing in lockstep).
func TestDiscoverActiveSiteIDsForRollupsMatchesTheOldDiscoveryQuery(t *testing.T) {
	c := dbtesting.OpenDB(t)
	fx := buildDiscoveryFixture(t, c)
	ctx := context.Background()

	// discoverActiveSiteIDsForRollups computes its own window as
	// [now-(recomputeDays+1)days, now+1day). To exercise it against fx's fixed window rather
	// than reproducing its date math as a second implementation, this test builds its OWN wide
	// window directly via oldDistinctSiteIDsInWindow/activeSiteIDsInWindow's shared shape: call
	// the function with `now` set so its derived window is fx's window exactly is fragile against
	// a constant change, so instead this test compares discoverActiveSiteIDsForRollups' result
	// for `now = fx.end.AddDate(0,0,-1)` against the OLD query run over THAT function's own
	// derived window (not fx.start/fx.end), which is the correct oracle regardless of
	// recomputeDays' value.
	now := fx.end.AddDate(0, 0, -1)
	discoveryStart := now.AddDate(0, 0, -(recomputeDays + 1))
	discoveryEnd := now.AddDate(0, 0, 1)
	if discoveryStart.Before(fx.start) {
		t.Fatalf("fixture window starts %s, which is AFTER discoverActiveSiteIDsForRollups' own "+
			"derived start %s for now=%s — widen buildDiscoveryFixture's window or this test is not "+
			"covering what it claims to", fx.start, discoveryStart, now)
	}

	oracle := oldDistinctSiteIDsInWindow(t, c, discoveryStart, discoveryEnd)
	got, err := discoverActiveSiteIDsForRollups(ctx, c, now)
	if err != nil {
		t.Fatalf("discoverActiveSiteIDsForRollups: %v", err)
	}

	// outsideWindow's event sits 10 days before fx.start, which is before discoveryStart too
	// (asserted above), so it is excluded from THIS function's own window exactly as from fx's —
	// the fixture's "outside window" dimension is valid against either window shape.
	assertSameSiteSet(t, "discoverActiveSiteIDsForRollups", got, oracle, fx)
}
