package journeys

// White-box test (package journeys, not journeys_test) for PR-1's L1 rewrite of this package's
// own site discovery: activeSiteIDsEver (run()'s call site). There was no test file in this
// package before PR-1 — see .woodpecker/test.yml for the new selector this test needs.

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// oldDistinctSiteIDsEver is the PRE-PR-1 query, kept verbatim as the oracle — see
// internal/aggregator/discovery_window_test.go's identically-reasoned oracle for the windowed
// call sites. Kept separately (not imported from that package) per PULSE-182 fix-round decision
// 2's own reasoning: this package's discovery is its own independent code, so its test's oracle
// is too.
func oldDistinctSiteIDsEver(t *testing.T, c *database.Client) map[string]bool {
	t.Helper()
	rows, err := c.DB().Query(`SELECT DISTINCT site_id FROM events`)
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

// TestActiveSiteIDsEverMatchesTheOldDiscoveryQuery is test (1) for this package's discovery
// rewrite. There is no window here — `run()`'s old query was `SELECT DISTINCT site_id FROM
// events` with no WHERE clause at all — so the fixture's dimensions are the ones that apply
// without a window:
//
//   - normal: a plain site with one pageview. Baseline.
//   - excludedAndConvicted: every event is excluded or carries a real conviction (via the
//     production MoveToQuarantine path) — discovery must still find it (see activeSiteIDsEver's
//     own doc comment: this picks which sites to process, not which events to count).
//   - softDeleted: `sites.deleted_at` set, with an event — must still be found.
//   - longAgo: its only event is far in the past. There IS no window for this function to
//     exclude it with, so — unlike the windowed call sites in internal/aggregator — this site
//     MUST be found active. This is the dimension that would catch an accidental window being
//     added where the old query never had one.
//   - noEvents: zero events anywhere — must never be found.
//   - twoPartitions: one event in last month's partition, one in this month's — proves the probe
//     finds a match regardless of which partition holds it.
//
// MUTATION CHECKS (run by hand, not automated — see the PR's own notes):
//   - drop `site_id = $1` from the probe → every site in the database becomes "active" the
//     moment ANY site has an event, so noEvents starts failing.
//   - add `WHERE deleted_at IS NULL` to the `SELECT id FROM sites` read → softDeleted fails.
func TestActiveSiteIDsEverMatchesTheOldDiscoveryQuery(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, c)

	now := time.Now().UTC()
	prevMonthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, -1, 0)
	for _, monthsAhead := range []int{-2, -1, 0} {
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

	normal := seed()
	seedEvent(normal.ID, now.Add(-2*time.Hour), false)

	excludedAndConvicted := seed()
	seedEvent(excludedAndConvicted.ID, now.Add(-2*time.Hour), true)
	convictedSession := uuid.New().String()
	convictedID := uuid.New().String()
	if _, err := c.DB().Exec(`
		INSERT INTO events (id, site_id, session_id, event_name, path, device_type, browser, timestamp, excluded)
		VALUES ($1, $2, $3, 'pageview', '/', 'desktop', 'Firefox', $4, false)`,
		convictedID, excludedAndConvicted.ID, convictedSession, now.Add(-2*time.Hour)); err != nil {
		t.Fatalf("seed pre-conviction event: %v", err)
	}
	dbtesting.ConvictPrevious(t, c, excludedAndConvicted.ID, convictedSession)
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM cerberus_decisions WHERE site_id = $1`, excludedAndConvicted.ID)
	})

	softDeleted := seed()
	seedEvent(softDeleted.ID, now.Add(-2*time.Hour), false)
	if _, err := c.DB().Exec(`UPDATE sites SET deleted_at = NOW() WHERE id = $1`, softDeleted.ID); err != nil {
		t.Fatalf("soft-delete site: %v", err)
	}

	longAgo := seed()
	seedEvent(longAgo.ID, prevMonthStart.AddDate(0, 0, -20), false)

	noEvents := seed()

	twoPartitions := seed()
	seedEvent(twoPartitions.ID, prevMonthStart.AddDate(0, 0, 1), false)
	seedEvent(twoPartitions.ID, now.Add(-2*time.Hour), false)

	// * `events` carries no FK to `sites` (only the legacy `events_old` does), so
	// * dbtesting.SeedSite's own per-site cleanup does not cascade here.
	fixtureSiteIDs := []string{normal.ID, excludedAndConvicted.ID, softDeleted.ID, longAgo.ID, noEvents.ID, twoPartitions.ID}
	t.Cleanup(func() {
		for _, id := range fixtureSiteIDs {
			_, _ = c.DB().Exec(`DELETE FROM events WHERE site_id = $1`, id)
		}
	})

	oracle := oldDistinctSiteIDsEver(t, c)
	got, err := activeSiteIDsEver(ctx, c)
	if err != nil {
		t.Fatalf("activeSiteIDsEver: %v", err)
	}
	gotSet := map[string]bool{}
	for _, id := range got {
		gotSet[id] = true
	}

	fixtureSites := []string{normal.ID, excludedAndConvicted.ID, softDeleted.ID, longAgo.ID, noEvents.ID, twoPartitions.ID}
	for _, id := range fixtureSites {
		if oracle[id] != gotSet[id] {
			t.Errorf("site %s active=%v, oracle (old DISTINCT query) says active=%v", id, gotSet[id], oracle[id])
		}
	}

	mustBeActive := map[string]string{
		normal.ID:               "normal site with an event",
		excludedAndConvicted.ID: "site whose events are all excluded or convicted",
		softDeleted.ID:          "soft-deleted site with an event",
		longAgo.ID:              "site whose only event is in the distant past (no window to exclude it)",
		twoPartitions.ID:        "site with events in two monthly partitions",
	}
	for id, why := range mustBeActive {
		if !gotSet[id] {
			t.Errorf("%s (id=%s) was not returned as active, want it to be", why, id)
		}
	}
	if gotSet[noEvents.ID] {
		t.Errorf("site with no events at all (id=%s) was returned as active, want it NOT to be", noEvents.ID)
	}
}
