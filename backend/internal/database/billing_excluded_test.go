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

// insertPageviewExcluded writes one pageview with an explicit `excluded` value.
//
// It exists separately from insertPageview (stats_filtered_pageviews_test.go),
// which hardcodes excluded=false, because the whole point here is to seed BOTH
// populations and prove the query separates them.
func insertPageviewExcluded(t *testing.T, c *database.Client, siteID string, ts time.Time, excluded bool) {
	t.Helper()
	id := uuid.New().String()
	_, err := c.DB().Exec(`
		INSERT INTO events (id, site_id, session_id, event_name, path, device_type, browser, timestamp, excluded)
		VALUES ($1, $2, $3, 'pageview', '/', 'desktop', 'Firefox', $4, $5)`,
		id, siteID, uuid.New().String(), ts, excluded,
	)
	if err != nil {
		t.Fatalf("insert pageview (excluded=%v): %v", excluded, err)
	}
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM events WHERE id = $1`, id)
	})
}

// GetOrgPageviewUsage decides two things a customer feels directly: what they are
// invoiced for, and — via internal/usagechecker calling SetOverLimit at 100% —
// whether their event ingestion is switched off entirely.
//
// `excluded` events are hidden from every dashboard and every stats read path.
// They are also written retroactively across the WHOLE retention window by
// internal/pagerules/reprocess.go whenever a customer edits their page rules. So
// without this filter a customer who excludes their own staging traffic watches it
// vanish from every chart while still being billed for it — and can have live
// ingestion cut off on the strength of it.
//
// MUTATION CHECK: remove `AND e.excluded = false` from GetOrgPageviewUsage and the
// excluded-only subtest reports 3 instead of 0, and the mixed subtest 5 instead of 2.
//
// A live database is required: this is a defect in a SQL WHERE clause, so a mocked
// store would return whatever it was told to and prove nothing.
func TestGetOrgPageviewUsageIgnoresExcludedEvents(t *testing.T) {
	c := dbtesting.OpenDB(t)
	orgID := dbtesting.SeedOrg(t, c)
	ensureEventsPartitions(t, c)

	// A window that is closed in the past on both ends, so nothing else drifts in.
	base := time.Now().UTC().Add(-3 * time.Hour)
	start := base.Add(-time.Hour)
	end := base.Add(time.Hour)

	for _, tc := range []struct {
		name             string
		billable, hidden int
		want             int64
	}{
		{"only billable traffic", 3, 0, 3},
		{"only excluded traffic", 0, 3, 0},
		{"mixed", 2, 3, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Fresh site per subtest so counts cannot leak between them.
			s := dbtesting.SeedSite(t, c, orgID)
			for i := 0; i < tc.billable; i++ {
				insertPageviewExcluded(t, c, s.ID, base, false)
			}
			for i := 0; i < tc.hidden; i++ {
				insertPageviewExcluded(t, c, s.ID, base, true)
			}

			got, err := c.GetOrgPageviewUsage(context.Background(), orgID, start, end)
			if err != nil {
				t.Fatalf("GetOrgPageviewUsage: %v", err)
			}
			if got != tc.want {
				t.Errorf("billed usage = %d, want %d (seeded %d billable + %d excluded).\n"+
					"Billing must count only what the customer can actually see; this figure also gates event ingestion at 100%% of plan.",
					got, tc.want, tc.billable, tc.hidden)
			}
		})
	}
}
