package database_test

import (
	"context"
	"errors"
	"sort"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestSelfHealSpansAreTheSameOnBothEngines (cut gate 9c): the page_daily aggregator's self-heal
// derives, from the conviction ledger, which site-days to recompute — each changed session's first and
// last row. Before the cut that is the decisions joined to Postgres `events`; after it the spans come
// from ClickHouse. On the same traffic both return the same spans: a two-row session spanning hours, a
// marked session, an excluded row counted in the span (the self-heal reads every row), a decision older
// than the lookback ignored, a decision for a session with no row dropped. Then a session convicted
// after the cut — its rows only in ClickHouse — is found, which the Postgres join never could; and with
// no spans source installed after the cut the derivation is an error, never the Postgres join.
//
// MUTATION CHECKS: ConvictionChangedSpans ignoring the cut (the post-cut session is missing); the
// ClickHouse branch keeping a session with no row (an extra zero span).
func TestSelfHealSpansAreTheSameOnBothEngines(t *testing.T) {
	ch := chRawConn(t)
	cc := chClient(t)
	pg := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, pg)
	siteID := dbtesting.SeedSite(t, pg, org).ID
	t.Cleanup(func() {
		_, _ = pg.DB().Exec(`DELETE FROM events WHERE site_id = $1`, siteID)
		_, _ = pg.DB().Exec(`DELETE FROM cerberus_decisions WHERE site_id = $1`, siteID)
	})
	base := time.Now().UTC().Truncate(time.Second).Add(-10 * time.Hour)
	row := func(session string, ts time.Time, excluded bool) {
		t.Helper()
		if _, err := pg.DB().Exec(`INSERT INTO events (id, site_id, session_id, event_name, path, device_type, timestamp, excluded)
			VALUES ($1, $2, $3, 'pageview', '/', 'desktop', $4, $5)`, uuid.NewString(), siteID, session, ts, excluded); err != nil {
			t.Fatalf("seed event: %v", err)
		}
	}
	decide := func(session string, at time.Time) {
		t.Helper()
		if _, err := pg.DB().Exec(`INSERT INTO cerberus_decisions (id, site_id, session_id, action, rule_id, method, decided_at)
			VALUES ($1, $2, $3, 'quarantine', 'test_rule', 'delayed', $4)`, uuid.NewString(), siteID, session, at); err != nil {
			t.Fatalf("seed decision: %v", err)
		}
	}
	row("long", base, false)
	row("long", base.Add(3*time.Hour), true) // excluded: still in the span
	decide("long", time.Now().Add(-time.Minute))
	decide("long", time.Now().Add(-2*time.Minute))
	row("single", base.Add(time.Hour), false)
	decide("single", time.Now().Add(-time.Minute))
	row("old-decision", base.Add(time.Hour), false)
	decide("old-decision", time.Now().Add(-48*time.Hour))
	decide("no-rows", time.Now().Add(-time.Minute))
	chLoadSiteFixture(t, pg, ch, siteID)
	since := time.Now().Add(-6 * time.Hour)

	key := func(spans []database.ConvictionChangedSpan) []string {
		var out []string
		for _, s := range spans {
			if s.SiteID != siteID {
				continue
			}
			out = append(out, s.First.UTC().Format(time.RFC3339Nano)+"|"+s.Last.UTC().Format(time.RFC3339Nano)+"|"+s.DecidedAt.UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano))
		}
		sort.Strings(out)
		return out
	}
	pgSpans, err := pg.ConvictionChangedSpans(ctx, since)
	if err != nil {
		t.Fatalf("Postgres spans: %v", err)
	}
	if got := key(pgSpans); len(got) != 2 {
		t.Fatalf("Postgres spans for the site: %v; want long and single", got)
	}

	database.SetPostgresEventsRetired(true)
	t.Cleanup(func() { database.SetPostgresEventsRetired(false) })
	if _, err := pg.ConvictionChangedSpans(ctx, since); !errors.Is(err, database.ErrPostgresEventsRetired) {
		t.Fatalf("after the cut with no spans source: %v; want ErrPostgresEventsRetired", err)
	}
	database.SetConvictionSpans(cc)
	t.Cleanup(func() { database.SetConvictionSpans(nil) })
	chSpans, err := pg.ConvictionChangedSpans(ctx, since)
	if err != nil {
		t.Fatalf("ClickHouse spans: %v", err)
	}
	if a, b := key(pgSpans), key(chSpans); len(a) != len(b) || (len(a) > 0 && a[0] != b[0]) || (len(a) > 1 && a[1] != b[1]) {
		t.Fatalf("on the same traffic:\n  Postgres   %v\n  ClickHouse %v", a, b)
	}

	// A session convicted after the cut: its rows only in ClickHouse.
	postCut := base.Add(5 * time.Hour)
	if _, err := ch.ExecContext(ctx, `INSERT INTO pulse.events (id, site_id, session_id, event_name, path, device_type, timestamp, excluded, _version, _deleted)
		VALUES (?, ?, 'post-cut', 'pageview', '/', 'desktop', ?, false, ?, 0)`, uuid.NewString(), siteID, chMicros(postCut), uint64(time.Now().UnixNano())); err != nil {
		t.Fatalf("post-cut row: %v", err)
	}
	decide("post-cut", time.Now().Add(-time.Minute))
	chSpans, err = pg.ConvictionChangedSpans(ctx, since)
	if err != nil {
		t.Fatalf("ClickHouse spans after the post-cut conviction: %v", err)
	}
	found := false
	for _, s := range chSpans {
		if s.SiteID == siteID && s.First.Equal(postCut) && s.Last.Equal(postCut) {
			found = true
		}
	}
	if !found || len(key(chSpans)) != 3 {
		t.Fatalf("after the cut the post-cut session's span is missing: %v", key(chSpans))
	}
}

// TestSelfHealSpansIncludeTheBotFilterHolds: after the cut the self-heal also learns the bot filter's
// holds, which it writes to pulse.conviction_holds directly with no cerberus_decisions row. A hold and
// a release (a tombstone) written since the lookback's start are changes, decided at the write's time;
// a session that also has a decision is decided at the newer of the two; a row the holds mirror wrote
// (a Postgres WAL position, not a clock) and a hold written before the lookback are not changes; a hold
// of a session with no stored row is dropped, as for a decision; and a site with stored rows and a hold
// but no `sites` row (a deleted site: the holds table has no foreign key) is dropped, because both
// consumers write Postgres rows keyed by the site and one such span failed the rollup writer's whole
// rollup_state upsert.
//
// MUTATION CHECKS: convictionChangedSpansAfterCut without the HoldChangesSince call (held and released
// missing); HoldChangesSince reading FINAL (released missing: FINAL leaves out a key whose newest row
// is a tombstone); `since` passed in seconds rather than nanoseconds (mirror and old appear); without
// the existingSiteIDs filter (the deleted site's span appears).
func TestSelfHealSpansIncludeTheBotFilterHolds(t *testing.T) {
	ch := chRawConn(t)
	cc := chClient(t)
	pg := dbtesting.OpenDB(t)
	ctx := context.Background()
	org := dbtesting.SeedOrg(t, pg)
	siteID := dbtesting.SeedSite(t, pg, org).ID
	deletedSite := uuid.NewString() // stored rows and a hold in ClickHouse, no sites row
	t.Cleanup(func() {
		_, _ = pg.DB().Exec(`DELETE FROM cerberus_decisions WHERE site_id = $1`, siteID)
		for _, site := range []string{siteID, deletedSite} {
			for _, q := range []string{`DELETE FROM pulse.events WHERE site_id = ?`, `DELETE FROM pulse.conviction_holds WHERE site_id = ?`} {
				_, _ = ch.ExecContext(context.Background(), q, site)
			}
		}
	})
	database.SetPostgresEventsRetired(true)
	t.Cleanup(func() { database.SetPostgresEventsRetired(false) })
	database.SetConvictionSpans(cc)
	t.Cleanup(func() { database.SetConvictionSpans(nil) })

	base := time.Now().UTC().Truncate(time.Second).Add(-30 * time.Hour)
	rowIn := func(site, session string, ts time.Time) {
		t.Helper()
		if _, err := ch.ExecContext(ctx, `INSERT INTO pulse.events (id, site_id, session_id, event_name, path, device_type, timestamp, excluded, _version, _deleted)
			VALUES (?, ?, ?, 'pageview', '/', 'desktop', ?, false, ?, 0)`, uuid.NewString(), site, session, chMicros(ts), uint64(time.Now().UnixNano())); err != nil {
			t.Fatalf("seed event: %v", err)
		}
	}
	holdIn := func(site, session string, version uint64, deleted uint8) {
		t.Helper()
		verdict := uuid.NewString()
		if deleted == 1 {
			verdict = "00000000-0000-0000-0000-000000000000"
		}
		if _, err := ch.ExecContext(ctx, `INSERT INTO pulse.conviction_holds (site_id, session_id, verdict_id, first_at, last_at, held_since, _version, _deleted)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, site, session, verdict, chMicros(base), chMicros(base), chMicros(base), version, deleted); err != nil {
			t.Fatalf("seed hold: %v", err)
		}
	}
	row := func(session string, ts time.Time) { t.Helper(); rowIn(siteID, session, ts) }
	hold := func(session string, version uint64, deleted uint8) {
		t.Helper()
		holdIn(siteID, session, version, deleted)
	}
	at := func(d time.Duration) time.Time { return time.Now().UTC().Add(d).Truncate(time.Microsecond) }
	ns := func(ts time.Time) uint64 { return uint64(ts.UnixNano()) }

	heldAt, releasedAt, bothAt := at(-3*time.Hour), at(-2*time.Hour), at(-time.Hour)
	row("held", base)
	row("held", base.Add(2*time.Hour))
	hold("held", ns(heldAt), 0)
	row("released", base.Add(time.Hour))
	hold("released", ns(at(-20*time.Hour)), 0) // before the lookback: a hold, then
	hold("released", ns(releasedAt), 1)        // its release inside it
	row("both", base.Add(3*time.Hour))
	hold("both", ns(bothAt), 0)
	if _, err := pg.DB().Exec(`INSERT INTO cerberus_decisions (id, site_id, session_id, action, rule_id, method, decided_at)
		VALUES ($1, $2, 'both', 'quarantine', 'test_rule', 'delayed', $3)`, uuid.NewString(), siteID, at(-5*time.Hour)); err != nil {
		t.Fatalf("seed decision: %v", err)
	}
	row("mirror", base)
	hold("mirror", 1_780_000_000_000, 0) // a WAL position: the previous filter's mirror
	row("old", base)
	hold("old", ns(at(-20*time.Hour)), 0)
	hold("no-rows", ns(at(-time.Hour)), 0)
	rowIn(deletedSite, "held", base)
	holdIn(deletedSite, "held", ns(heldAt), 0)

	since := time.Now().Add(-6 * time.Hour)
	spans, err := pg.ConvictionChangedSpans(ctx, since)
	if err != nil {
		t.Fatalf("spans: %v", err)
	}
	type key struct{ first, last, decided string }
	got := map[key]bool{}
	for _, s := range spans {
		if s.SiteID == deletedSite {
			t.Fatalf("a span for a site with no sites row: %+v", s)
		}
		if s.SiteID != siteID {
			continue
		}
		got[key{s.First.UTC().Format(time.RFC3339), s.Last.UTC().Format(time.RFC3339), s.DecidedAt.UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano)}] = true
	}
	want := map[key]bool{
		{base.Format(time.RFC3339), base.Add(2 * time.Hour).Format(time.RFC3339), heldAt.Format(time.RFC3339Nano)}:                    true,
		{base.Add(time.Hour).Format(time.RFC3339), base.Add(time.Hour).Format(time.RFC3339), releasedAt.Format(time.RFC3339Nano)}:     true,
		{base.Add(3 * time.Hour).Format(time.RFC3339), base.Add(3 * time.Hour).Format(time.RFC3339), bothAt.Format(time.RFC3339Nano)}: true,
	}
	if len(got) != len(want) {
		t.Fatalf("spans for the site: %v\nwant %v", got, want)
	}
	for k := range want {
		if !got[k] {
			t.Fatalf("missing span %v; got %v", k, got)
		}
	}
}
