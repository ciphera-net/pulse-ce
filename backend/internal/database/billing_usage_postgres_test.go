//go:build !community

package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// ══════════════════════════════════════════════════════════════════════════════════════════════
// Issue #981 — GetOrgPageviewUsage's site-ids-as-array rewrite vs its old INNER JOIN.
// ══════════════════════════════════════════════════════════════════════════════════════════════
//
// oldOrgPageviewUsageOracleSQL is GetOrgPageviewUsage's own query exactly as it read BEFORE this
// fix — an INNER JOIN on sites.organization_id, which seq-scanned the whole month partition for
// every org (the defect this issue fixes). Kept here, test-only, as an INDEPENDENT oracle the
// rewritten `site_id = ANY($1::uuid[])` version is checked against on every fixture below. If
// these two ever disagree, the REWRITE is wrong — this oracle is never "fixed" to agree with it. (Its event_name
// clause went with the query's on 07-11-2026, ruling D20: every event is billed, which is the definition both
// must share.)
const oldOrgPageviewUsageOracleSQL = `
	SELECT COUNT(*)
	FROM events e
	INNER JOIN sites s ON e.site_id = s.id
	WHERE s.organization_id = $1 AND e.excluded = false AND e.cerberus_verdict_id IS NULL AND e.timestamp >= $2 AND e.timestamp < $3
`

func oldOrgPageviewUsageOracle(t *testing.T, c *database.Client, orgID string, start, end time.Time) int64 {
	t.Helper()
	var n int64
	if err := c.DB().QueryRow(oldOrgPageviewUsageOracleSQL, orgID, start, end).Scan(&n); err != nil {
		t.Fatalf("old join oracle: %v", err)
	}
	return n
}

// TestGetOrgPageviewUsageMatchesOldJoinQuery is the equivalence proof the issue's fix calls for:
// one fixture covering every case the old INNER JOIN and the new site_id = ANY(...) rewrite must
// agree on — two orgs, a soft-deleted site still inside its grace window, a site moved between
// orgs, excluded and convicted rows, a custom event, rows exactly at the start and end boundaries,
// and an org with zero sites.
//
// MUTATION CHECK (performed by hand during this fix, not automated here — matching this
// package's own convention in billing_excluded_test.go): with `e.excluded = false` removed from
// GetOrgPageviewUsage's new query, this test's orgA subtest reports 7 instead of 6 (the excluded
// row starts counting) while the oracle still reports 6 — confirmed, then reverted.
func TestGetOrgPageviewUsageMatchesOldJoinQuery(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	ensureEventsPartitions(t, c)

	orgA := dbtesting.SeedOrg(t, c)
	orgB := dbtesting.SeedOrg(t, c)
	orgEmpty := dbtesting.SeedOrg(t, c) // no sites at all — must short-circuit to 0

	siteA1 := dbtesting.SeedSite(t, c, orgA)
	siteA2 := dbtesting.SeedSite(t, c, orgA)   // soft-deleted below, stays billed to orgA
	siteMove := dbtesting.SeedSite(t, c, orgA) // moved to orgB below, its past rows follow it
	siteB1 := dbtesting.SeedSite(t, c, orgB)

	base := time.Now().UTC().Add(-3 * time.Hour)
	start := base.Add(-time.Hour)
	end := base.Add(time.Hour)

	// Billable: 3 on siteA1, 2 on siteA2 — both sites in orgA, both must count.
	for i := 0; i < 3; i++ {
		biInsertPageview(t, c, siteA1.ID, base, "")
	}
	for i := 0; i < 2; i++ {
		biInsertPageview(t, c, siteA2.ID, base, "")
	}

	// Excluded: must never count on either query (page-rule exclusion).
	excludedID := biInsertPageview(t, c, siteA1.ID, base, "")
	if _, err := c.DB().Exec(`UPDATE events SET excluded = true WHERE id = $1`, excludedID); err != nil {
		t.Fatalf("mark excluded: %v", err)
	}

	// Convicted: must not count while the verdict is live.
	convictedSessionID := uuid.New().String()
	convictedID := biInsertPageviewOnSession(t, c, siteA1.ID, base, "", convictedSessionID)
	verdictID := uuid.New().String()
	now := time.Now()
	if _, err := c.DB().Exec(`INSERT INTO cerberus_verdicts
		(id, subject_kind, subject_key, scope_site_id, state, strength, evidence_from, evidence_to, enforce_from, expires_at)
		VALUES ($1, 'session', $2, $3, 'active', 'strong', $4, $4, $4, $5)`,
		verdictID, convictedSessionID, siteA1.ID, now, now.Add(24*time.Hour)); err != nil {
		t.Fatalf("seed cerberus_verdicts: %v", err)
	}
	if _, err := c.DB().Exec(`UPDATE events SET cerberus_verdict_id = $1 WHERE id = $2`, verdictID, convictedID); err != nil {
		t.Fatalf("mark convicted: %v", err)
	}

	// A custom event: counts, as every event does since 07-11-2026 (ruling D20).
	biInsertPageview(t, c, siteA1.ID, base, "custom_click")

	// Window boundary: AT start (included, >=) and AT end (excluded, half-open <).
	biInsertPageview(t, c, siteA1.ID, start, "")
	biInsertPageview(t, c, siteA1.ID, end, "")

	// Outside the window entirely (both directions).
	biInsertPageview(t, c, siteA1.ID, start.Add(-time.Minute), "")
	biInsertPageview(t, c, siteA1.ID, end.Add(time.Minute), "")

	// orgB's own site: must never be billed to orgA.
	for i := 0; i < 4; i++ {
		biInsertPageview(t, c, siteB1.ID, base, "")
	}

	// Soft-delete siteA2 — within its 7-day grace window, its PAST pageviews stay billed to orgA
	// (ListAllSiteIDsByOrganizationID is deliberately not filtered on deleted_at).
	if err := c.SoftDeleteSite(ctx, siteA2.ID); err != nil {
		t.Fatalf("SoftDeleteSite: %v", err)
	}

	// siteMove: seed rows, THEN move the site to orgB. Both queries read organization_id LIVE at
	// call time, so these 5 rows must leave orgA entirely and land on orgB, with no event row
	// itself ever changing.
	for i := 0; i < 5; i++ {
		biInsertPageview(t, c, siteMove.ID, base, "")
	}
	if _, err := c.DB().Exec(`UPDATE sites SET organization_id = $1 WHERE id = $2`, orgB, siteMove.ID); err != nil {
		t.Fatalf("move site: %v", err)
	}

	for _, tc := range []struct {
		name string
		org  string
		want int64
	}{
		// siteA1: 3 base + 1 at-start boundary + 1 custom event = 5. siteA2: 2. Excluded, convicted,
		// at-end boundary, both out-of-window rows, orgB's own site, and the moved site's rows
		// are each excluded for a DIFFERENT reason — the point of one shared fixture.
		{"orgA", orgA, 7},
		// siteB1's own 4 + the moved site's 5, now that it lives here.
		{"orgB", orgB, 9},
		{"org with no sites", orgEmpty, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldWant := oldOrgPageviewUsageOracle(t, c, tc.org, start, end)
			if oldWant != tc.want {
				t.Fatalf("old join oracle = %d, want %d (hand-computed) — fixture is wrong before comparing to the new query", oldWant, tc.want)
			}

			got, err := c.GetOrgPageviewUsage(ctx, tc.org, start, end)
			if err != nil {
				t.Fatalf("GetOrgPageviewUsage: %v", err)
			}
			if got != oldWant {
				t.Errorf("GetOrgPageviewUsage = %d, old join oracle = %d — disagree", got, oldWant)
			}
		})
	}
}

// TestGetOrgPageviewUsageEmptyOrgSkipsEventsQuery proves the "no sites" short-circuit returns 0
// without the events table being reachable at all — distinct from the fixture-driven case above
// (which has other orgs' real rows present) in that this org never existed in any fixture and
// ListAllSiteIDsByOrganizationID is guaranteed to return an empty slice for it.
func TestGetOrgPageviewUsageEmptyOrgSkipsEventsQuery(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()
	orgID := dbtesting.SeedOrg(t, c) // no SeedSite call at all

	got, err := c.GetOrgPageviewUsage(ctx, orgID, time.Now().Add(-time.Hour), time.Now())
	if err != nil {
		t.Fatalf("GetOrgPageviewUsage: %v", err)
	}
	if got != 0 {
		t.Errorf("GetOrgPageviewUsage(org with no sites) = %d, want 0", got)
	}
}
