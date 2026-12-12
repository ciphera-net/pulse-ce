package database_test

import (
	"context"
	"errors"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestVisiblePageviewsCountIsTheSameOnBothEngines (cut gate 9c): the page_daily drift check's live
// side, database.CountVisiblePageviews, counts the same visible pageviews on ClickHouse (after the
// cut) as on Postgres (before it), on the same traffic: three visible pageviews counted; an excluded
// row, a convicted row, a custom event, a row before the window and a row AT its end (the window is
// half-open) not counted; and a session held without a mark (the shape of a conviction after the cut)
// hidden on both engines. Then what only ClickHouse holds after the cut — a pageview written after it
// — is counted, and with no ClickHouse read installed the count is an error, never Postgres' frozen
// number.
//
// MUTATION CHECKS: CountVisiblePageviews ignoring the cut (the post-cut pageview is missing: 3, want
// 4); the ClickHouse statement without the held-session anti-join (4 on the same traffic, want 3);
// without FINAL (a newer, excluded version of a row is counted).
func TestVisiblePageviewsCountIsTheSameOnBothEngines(t *testing.T) {
	ch := chRawConn(t)
	cc := chClient(t)
	pg := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, pg)
	siteID := dbtesting.SeedSite(t, pg, org).ID
	t.Cleanup(func() {
		_, _ = pg.DB().Exec(`DELETE FROM events WHERE site_id = $1`, siteID)
		_, _ = pg.DB().Exec(`DELETE FROM cerberus_session_holds WHERE site_id = $1`, siteID)
		_, _ = pg.DB().Exec(`DELETE FROM cerberus_verdicts WHERE scope_site_id = $1`, siteID)
	})

	start := time.Now().UTC().Truncate(time.Hour).Add(-6 * time.Hour)
	end := start.Add(4 * time.Hour)
	verdict := uuid.NewString()
	if _, err := pg.DB().Exec(`INSERT INTO cerberus_verdicts (id, subject_kind, subject_key, scope_site_id, state, strength, evidence_from, evidence_to, enforce_from, expires_at)
		VALUES ($1, 'session', 'held', $2, 'active', 'strong', now(), now(), now(), now() + interval '1 day')`, verdict, siteID); err != nil {
		t.Fatalf("seed verdict: %v", err)
	}
	row := func(session, event string, ts time.Time, excluded bool, verdictID *string) string {
		t.Helper()
		id := uuid.NewString()
		if _, err := pg.DB().Exec(`INSERT INTO events (id, site_id, session_id, event_name, path, device_type, timestamp, excluded, cerberus_verdict_id)
			VALUES ($1, $2, $3, $4, '/', 'desktop', $5, $6, $7)`, id, siteID, session, event, ts, excluded, verdictID); err != nil {
			t.Fatalf("seed event: %v", err)
		}
		return id
	}
	row("visible-1", "pageview", start.Add(10*time.Minute), false, nil)
	row("visible-1", "pageview", start.Add(20*time.Minute), false, nil)
	row("visible-2", "pageview", end.Add(-time.Microsecond), false, nil)
	row("excluded", "pageview", start.Add(time.Hour), true, nil)
	row("convicted", "pageview", start.Add(time.Hour), false, &verdict)
	row("custom", "signup", start.Add(time.Hour), false, nil)
	row("before", "pageview", start.Add(-time.Microsecond), false, nil)
	row("at-end", "pageview", end, false, nil)
	row("held", "pageview", start.Add(2*time.Hour), false, nil)
	chLoadSiteFixture(t, pg, ch, siteID)

	// The held session: a hold and no mark, on both engines (loaded after the fixture, whose holds
	// sync derives holds from marks and would drop it).
	if _, err := pg.DB().Exec(`INSERT INTO cerberus_session_holds (site_id, session_id, verdict_id, first_at, last_at) VALUES ($1, 'held', $2, $3, $3)`,
		siteID, verdict, start.Add(2*time.Hour)); err != nil {
		t.Fatalf("seed hold: %v", err)
	}
	if _, err := ch.ExecContext(ctx, `INSERT INTO pulse.conviction_holds (site_id, session_id, verdict_id, first_at, last_at, held_since, _version, _deleted)
		VALUES (?, 'held', ?, ?, ?, ?, ?, 0)`, siteID, verdict, chMicros(start.Add(2*time.Hour)), chMicros(start.Add(2*time.Hour)), chMicros(time.Now()), uint64(time.Now().UnixNano())); err != nil {
		t.Fatalf("seed ClickHouse hold: %v", err)
	}
	// A newer, excluded version of one visible row in ClickHouse only, unmerged: FINAL reads the
	// newer version; Postgres' row is excluded too.
	if _, err := pg.DB().Exec(`UPDATE events SET excluded = true WHERE site_id = $1 AND session_id = 'visible-2'`, siteID); err != nil {
		t.Fatal(err)
	}
	if _, err := ch.ExecContext(ctx, `INSERT INTO pulse.events (id, site_id, session_id, event_name, path, device_type, timestamp, excluded, _version, _deleted)
		SELECT id, site_id, session_id, event_name, path, device_type, timestamp, true, _version + 1, 0
		  FROM pulse.events FINAL WHERE site_id = {site_id:UUID} AND session_id = 'visible-2' AND _deleted = 0`,
		chdriver.Named("site_id", siteID)); err != nil {
		t.Fatalf("newer ClickHouse version: %v", err)
	}

	before, err := pg.CountVisiblePageviews(ctx, siteID, start, end)
	if err != nil {
		t.Fatalf("Postgres count: %v", err)
	}
	if before != 2 {
		t.Fatalf("Postgres count = %d, want 2 (visible-1 twice; visible-2 excluded since)", before)
	}

	database.SetPostgresEventsRetired(true)
	t.Cleanup(func() { database.SetPostgresEventsRetired(false) })
	if _, err := pg.CountVisiblePageviews(ctx, siteID, start, end); !errors.Is(err, database.ErrPostgresEventsRetired) {
		t.Fatalf("after the cut with no ClickHouse read installed: %v; want ErrPostgresEventsRetired", err)
	}
	database.SetVisiblePageviewsCHArm(cc.VisiblePageviewsCHArm(20*time.Second, 2*time.Second))
	t.Cleanup(func() { database.SetVisiblePageviewsCHArm(nil) })
	after, err := pg.CountVisiblePageviews(ctx, siteID, start, end)
	if err != nil {
		t.Fatalf("ClickHouse count: %v", err)
	}
	if after != before {
		t.Fatalf("on the same traffic ClickHouse counts %d, Postgres %d", after, before)
	}

	// A pageview written after the cut: only in ClickHouse, counted.
	if _, err := ch.ExecContext(ctx, `INSERT INTO pulse.events (id, site_id, session_id, event_name, path, device_type, timestamp, excluded, _version, _deleted)
		VALUES (?, ?, 'post-cut', 'pageview', '/', 'desktop', ?, false, ?, 0)`,
		uuid.NewString(), siteID, chMicros(start.Add(3*time.Hour)), uint64(time.Now().UnixNano())); err != nil {
		t.Fatalf("post-cut row: %v", err)
	}
	if got, err := pg.CountVisiblePageviews(ctx, siteID, start, end); err != nil || got != before+1 {
		t.Fatalf("after the cut: %d (%v); want %d with the post-cut pageview", got, err, before+1)
	}
}
