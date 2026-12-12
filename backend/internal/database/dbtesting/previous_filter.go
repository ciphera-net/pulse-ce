package dbtesting

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"

	"github.com/ciphera/pulse-backend/internal/database"
)

// The previous bot filter's code is gone (26-11-2026) and its Postgres tables stay until Cerberus v2's PR 3
// drops them (an internal note §7). The Postgres reads still leave out a marked
// row and a held session, and the Postgres self-heal reads its ledger (cerberus_decisions) joined to the rows,
// so the tests of those reads write what its conviction and its release wrote.

// ConvictPrevious writes what a conviction of the previous filter left for the self-heal: an enforcing session
// verdict, the mark on every row of the session, its hold, and a 'quarantine' ledger row. It returns how many
// rows it marked and the verdict.
func ConvictPrevious(t *testing.T, c *database.Client, siteID, session string) (int64, string) {
	t.Helper()
	verdict := uuid.NewString()
	now := time.Now().UTC()
	if _, err := c.DB().Exec(`INSERT INTO cerberus_verdicts (id, subject_kind, subject_key, scope_site_id, state, strength, grounds,
		evidence_from, evidence_to, enforce_from, expires_at)
		VALUES ($1, 'session', 'heuristic', $2, 'enforcing', 'strong', '{"reason": "heuristic"}', $3, $4, $3, $5)`,
		verdict, siteID, now.Add(-30*24*time.Hour), now, now.Add(24*time.Hour)); err != nil {
		t.Fatalf("insert the verdict: %v", err)
	}
	res, err := c.DB().Exec(`UPDATE events SET cerberus_verdict_id = $3 WHERE site_id = $1 AND session_id = $2`, siteID, session, verdict)
	if err != nil {
		t.Fatalf("mark the rows: %v", err)
	}
	marked, _ := res.RowsAffected()
	if _, err := c.DB().Exec(`
		-- cerberus-visibility-exempt: test fixture. It holds the session it just convicted, over all its rows.
		INSERT INTO cerberus_session_holds (site_id, session_id, verdict_id, first_at, last_at, held_since)
		SELECT site_id, session_id, $3, min(timestamp), max(timestamp), now() FROM events
		 WHERE site_id = $1 AND session_id = $2 GROUP BY site_id, session_id`, siteID, session, verdict); err != nil {
		t.Fatalf("hold the session: %v", err)
	}
	previousLedger(t, c, siteID, session, "quarantine", "")
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM cerberus_session_holds WHERE site_id = $1`, siteID)
		_, _ = c.DB().Exec(`UPDATE events SET cerberus_verdict_id = NULL WHERE site_id = $1`, siteID)
		_, _ = c.DB().Exec(`DELETE FROM cerberus_verdicts WHERE scope_site_id = $1`, siteID)
		_, _ = c.DB().Exec(`DELETE FROM cerberus_decisions WHERE site_id = $1`, siteID)
	})
	return marked, verdict
}

// ReleasePrevious clears the session's marks and its hold and writes a 'restore' ledger row, as a release of
// the previous filter did.
func ReleasePrevious(t *testing.T, c *database.Client, siteID, session string) {
	t.Helper()
	if _, err := c.DB().Exec(`UPDATE events SET cerberus_verdict_id = NULL WHERE site_id = $1 AND session_id = $2`, siteID, session); err != nil {
		t.Fatalf("clear the marks: %v", err)
	}
	if _, err := c.DB().Exec(`DELETE FROM cerberus_session_holds WHERE site_id = $1 AND session_id = $2`, siteID, session); err != nil {
		t.Fatalf("release the hold: %v", err)
	}
	previousLedger(t, c, siteID, session, "restore", "operator")
}

func previousLedger(t *testing.T, c *database.Client, siteID, session, action, basis string) {
	t.Helper()
	var restoreBasis any
	if basis != "" {
		restoreBasis = basis
	}
	if _, err := c.DB().Exec(`INSERT INTO cerberus_decisions (id, site_id, session_id, action, rule_id, method, confidence, restore_basis, decided_at)
		VALUES ($1, $2, $3, $4, 'heuristic', 'delayed', 0.9, $5, now())`, uuid.NewString(), siteID, session, action, restoreBasis); err != nil {
		t.Fatalf("write the %s ledger row: %v", action, err)
	}
}

// PreviousVerdict inserts an enforcing session verdict of the previous bot filter scoped to siteID, and
// deletes it when the test ends.
func PreviousVerdict(t *testing.T, c *database.Client, siteID string) string {
	t.Helper()
	id := uuid.NewString()
	from := time.Now().UTC().Add(-48 * time.Hour)
	if _, err := c.DB().Exec(`INSERT INTO cerberus_verdicts (id, subject_kind, subject_key, scope_site_id, state, strength, grounds,
		evidence_from, evidence_to, enforce_from, expires_at)
		VALUES ($1, 'session', 'test', $2, 'enforcing', 'strong', '{"reason": "test"}', $3, $4, $3, $5)`,
		id, siteID, from, time.Now().UTC(), time.Now().UTC().Add(24*time.Hour)); err != nil {
		t.Fatalf("insert the previous filter's verdict: %v", err)
	}
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM cerberus_session_holds WHERE verdict_id = $1`, id)
		_, _ = c.DB().Exec(`UPDATE events SET cerberus_verdict_id = NULL WHERE cerberus_verdict_id = $1`, id)
		_, _ = c.DB().Exec(`DELETE FROM cerberus_verdicts WHERE id = $1`, id)
	})
	return id
}

// HoldPrevious holds a session in Postgres (cerberus_session_holds) under verdict, over [first, last],
// as the previous filter's conviction left it.
func HoldPrevious(t *testing.T, c *database.Client, siteID, sessionID, verdict string, first, last time.Time) {
	t.Helper()
	if _, err := c.DB().Exec(`INSERT INTO cerberus_session_holds (site_id, session_id, verdict_id, first_at, last_at, held_since)
		VALUES ($1, $2, $3, $4, $5, now())`, siteID, sessionID, verdict, first.UTC(), last.UTC()); err != nil {
		t.Fatalf("hold the session: %v", err)
	}
}

// SyncPreviousHolds derives the Postgres holds of the named sessions from their marks, as the previous filter's
// holds sync did (its invariant H): a session with a marked row is held over all its rows, the first holder
// keeping the hold, and a named session with no marked row loses its hold.
func SyncPreviousHolds(t *testing.T, c *database.Client, siteID string, sessions []string) {
	t.Helper()
	if _, err := c.DB().Exec(`
		WITH named AS (SELECT unnest($2::text[]) AS session_id),
		marked AS (
			SELECT e.session_id,
			       (array_agg(e.cerberus_verdict_id ORDER BY e.timestamp, e.id) FILTER (WHERE e.cerberus_verdict_id IS NOT NULL))[1] AS verdict_id,
			       min(e.timestamp) AS first_at, max(e.timestamp) AS last_at
			  FROM events e JOIN named n ON n.session_id = e.session_id
			 WHERE e.site_id = $1::uuid
			 GROUP BY e.session_id
			HAVING count(*) FILTER (WHERE e.cerberus_verdict_id IS NOT NULL) > 0
		), released AS (
			DELETE FROM cerberus_session_holds h USING named n
			 WHERE h.site_id = $1::uuid AND h.session_id = n.session_id
			   AND h.session_id NOT IN (SELECT session_id FROM marked)
		)
		INSERT INTO cerberus_session_holds (site_id, session_id, verdict_id, first_at, last_at, held_since)
		SELECT $1::uuid, session_id, verdict_id, first_at, last_at, now() FROM marked
		ON CONFLICT (site_id, session_id) DO UPDATE SET first_at = EXCLUDED.first_at, last_at = EXCLUDED.last_at`,
		siteID, pq.Array(sessions)); err != nil {
		t.Fatalf("derive the previous filter's holds from the marks: %v", err)
	}
}
