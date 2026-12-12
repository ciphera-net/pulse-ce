package dbtesting

import (
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
)

// DayVisits is a closed day's traffic as raw events: Visits single-pageview visits, each its own
// session, each carrying the same measurements. A nil measurement is not sent (NULL), so the day
// reports that metric as not measured.
//
// The day series (GetTimeSeriesStats' day branch) computes every past day from raw events since
// the dashboard rollups were retired (PUL-17 Phase 2), so a test that needs a closed day with known
// numbers seeds the events those numbers come from: Visits pageviews, Visits visitors, Visits
// visits, a bounce rate of 100 %, and EngagedDuration / ScrollDepth / VisibleDuration as the day's
// averages. (Until then such a test seeded a confirmed dashboard_daily row, which could hold
// numbers no real day has.)
type DayVisits struct {
	Visits                                        int
	EngagedDuration, ScrollDepth, VisibleDuration *float64
}

// SeedDayVisits writes d's events at at, at+1s, … (at is an instant inside the site-local day the
// test means; the caller owns the events partition) and removes them on cleanup.
func SeedDayVisits(t *testing.T, c *database.Client, siteID string, at time.Time, d DayVisits) {
	t.Helper()
	ids := make([]string, 0, d.Visits)
	for i := 0; i < d.Visits; i++ {
		id := uuid.New().String()
		if _, err := c.DB().Exec(`
			INSERT INTO events (id, site_id, session_id, visitor_id, event_name, path, device_type, timestamp,
				excluded, engaged_duration, scroll_depth, visible_duration)
			VALUES ($1, $2, $3, $3, 'pageview', '/', 'desktop', $4, false, $5, $6, $7)`,
			id, siteID, fmt.Sprintf("dayvisit-%s", uuid.New().String()), at.Add(time.Duration(i)*time.Second),
			d.EngagedDuration, d.ScrollDepth, d.VisibleDuration); err != nil {
			t.Fatalf("seed day visit %d at %s: %v", i, at, err)
		}
		ids = append(ids, id)
	}
	t.Cleanup(func() {
		for _, id := range ids {
			_, _ = c.DB().Exec(`
				-- cerberus-visibility-exempt: test fixture cleanup, deletes the rows it seeded by id.
				DELETE FROM events WHERE id = $1`, id)
		}
	})
}
