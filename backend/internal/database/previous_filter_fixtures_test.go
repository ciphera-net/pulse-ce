package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// The previous bot filter's Postgres tables (cerberus_verdicts, cerberus_session_holds, quarantined_events)
// outlive its code until Cerberus v2's PR 3 drops them (an internal note §7),
// and the Postgres read leaves still leave out a marked row and a held session. Its writers are gone, so the
// tests of those reads write the rows directly here.

func f64(v float64) *float64 { return &v }

// ensureQuarantinePartitions creates quarantined_events' monthly partitions around now: the month boundary
// bites both directions on a fresh database.
func ensureQuarantinePartitions(t *testing.T, c *database.Client) {
	t.Helper()
	for _, monthsAhead := range []int{-2, -1, 0, 1} {
		if _, err := c.DB().Exec(`SELECT create_monthly_partition_quarantine($1)`, monthsAhead); err != nil {
			t.Fatalf("create quarantine partition (months_ahead=%d): %v", monthsAhead, err)
		}
	}
}

func previousVerdict(t *testing.T, c *database.Client, siteID string) string {
	t.Helper()
	return dbtesting.PreviousVerdict(t, c, siteID)
}

func holdPreviousSession(t *testing.T, c *database.Client, siteID, sessionID, verdict string, first, last time.Time) {
	t.Helper()
	dbtesting.HoldPrevious(t, c, siteID, sessionID, verdict, first, last)
}

// convictPreviousSession marks every Postgres row of the session with a new verdict and holds the session over
// its rows, as the previous filter's conviction did before the cut. It returns the verdict.
func convictPreviousSession(t *testing.T, c *database.Client, siteID, sessionID string) string {
	t.Helper()
	verdict := previousVerdict(t, c, siteID)
	var first, last time.Time
	if err := c.DB().QueryRow(`SELECT min(timestamp), max(timestamp) FROM events WHERE site_id = $1 AND session_id = $2`,
		siteID, sessionID).Scan(&first, &last); err != nil {
		t.Fatalf("read the session's rows (a session to convict needs one): %v", err)
	}
	if _, err := c.DB().Exec(`UPDATE events SET cerberus_verdict_id = $3 WHERE site_id = $1 AND session_id = $2`,
		siteID, sessionID, verdict); err != nil {
		t.Fatalf("mark the session's rows: %v", err)
	}
	holdPreviousSession(t, c, siteID, sessionID, verdict, first, last)
	return verdict
}

// releasePreviousSession clears the session's marks and its hold, as a release did.
func releasePreviousSession(t *testing.T, c *database.Client, siteID, sessionID string) {
	t.Helper()
	if _, err := c.DB().Exec(`UPDATE events SET cerberus_verdict_id = NULL WHERE site_id = $1 AND session_id = $2`, siteID, sessionID); err != nil {
		t.Fatalf("clear the marks: %v", err)
	}
	if _, err := c.DB().Exec(`DELETE FROM cerberus_session_holds WHERE site_id = $1 AND session_id = $2`, siteID, sessionID); err != nil {
		t.Fatalf("release the hold: %v", err)
	}
}

// seedSessionPageview writes one pageview at ts for the given session (Postgres events).
func seedSessionPageview(t *testing.T, c *database.Client, siteID, session string, ts time.Time) {
	t.Helper()
	ev := &database.Event{SiteID: siteID, SessionID: session, ID: uuid.New().String()}
	database.FillEvent(ev, 1)
	ev.EventName = "pageview"
	ev.Excluded = false
	ev.Timestamp = ts
	ev.CreatedAt = ts
	if err := c.CreateEvent(context.Background(), ev); err != nil {
		t.Fatalf("seed event: %v", err)
	}
}

// pgEventsFixture is a migrated database with events partitions and one site, cleaned up after the test.
func pgEventsFixture(t *testing.T) (*database.Client, string) {
	t.Helper()
	c := dbtesting.OpenDB(t)
	ensureEventsPartitions(t, c)
	orgID := dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, orgID)
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM events WHERE site_id = $1`, site.ID)
		_, _ = c.DB().Exec(`DELETE FROM cerberus_session_holds WHERE site_id = $1`, site.ID)
		_, _ = c.DB().Exec(`DELETE FROM cerberus_verdicts WHERE scope_site_id = $1`, site.ID)
	})
	return c, site.ID
}

func syncPreviousHolds(t *testing.T, c *database.Client, siteID string, sessions []string) {
	t.Helper()
	dbtesting.SyncPreviousHolds(t, c, siteID, sessions)
}

func mustExecT(t *testing.T, c *database.Client, query string, args ...any) {
	t.Helper()
	if _, err := c.DB().Exec(query, args...); err != nil {
		t.Fatalf("exec %q: %v", query, err)
	}
}
