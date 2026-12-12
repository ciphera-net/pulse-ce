package database

import (
	"context"
	"testing"
	"time"
)

// The episode ledger behind the customer-facing "tracking script went quiet"
// notifier (migration 183). What it has to guarantee, each pinned below:
//   - opening is idempotent and started_at NEVER moves — it is the dedup key's
//     episode component, so a repeat pass must find the same key;
//   - a site is "recovered" exactly when its last_event_at is later than the
//     open episode's started_at — no threshold, no clock;
//   - closing returns the episode once and nil afterwards;
//   - a second silence after a recovery is a NEW episode with a new start.
func TestInstallSilenceEpisodeLifecycle(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	orgID := seedOrg(t, c)
	site := seedSite(t, c, orgID)
	// seedSite returns only ID and OrganizationID; the domain it wrote is read
	// back from the row rather than assumed from the fixture's convention.
	var domain string
	if err := c.getDB().QueryRow(`SELECT domain FROM sites WHERE id = $1`, site.ID).Scan(&domain); err != nil {
		t.Fatalf("read seeded domain: %v", err)
	}

	// Postgres keeps microseconds; compare at that precision.
	t0 := time.Now().Add(-20 * 24 * time.Hour).UTC().Truncate(time.Microsecond)
	if _, err := c.getDB().Exec(`UPDATE sites SET first_event_at = $2, last_event_at = $3 WHERE id = $1`,
		site.ID, t0.Add(-24*time.Hour), t0); err != nil {
		t.Fatalf("seed telemetry: %v", err)
	}

	// Silent since t0: open the episode.
	ep, err := c.OpenInstallSilenceEpisode(ctx, site.ID, t0)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if !ep.StartedAt.Equal(t0) || ep.EndedAt != nil || ep.SiteID != site.ID {
		t.Fatalf("opened episode = %+v, want started_at %v and no end", ep, t0)
	}

	// A repeat pass with a DIFFERENT startedAt gets the SAME episode back and
	// the start has not moved — otherwise every pass would mint a new dedup key.
	again, err := c.OpenInstallSilenceEpisode(ctx, site.ID, t0.Add(time.Hour))
	if err != nil {
		t.Fatalf("re-open: %v", err)
	}
	if again.ID != ep.ID || !again.StartedAt.Equal(t0) {
		t.Fatalf("re-open changed the episode: got id=%s started=%v, want id=%s started=%v", again.ID, again.StartedAt, ep.ID, t0)
	}

	// Still silent: nothing has recovered.
	rec, err := c.ListRecoveredInstallSilences(ctx)
	if err != nil {
		t.Fatalf("list recovered: %v", err)
	}
	for _, r := range rec {
		if r.Episode.SiteID == site.ID {
			t.Fatalf("a site whose last_event_at equals its episode start was reported recovered: %+v", r)
		}
	}

	// An event arrives: last_event_at moves past started_at → recovered.
	t1 := time.Now().Add(-time.Hour).UTC().Truncate(time.Microsecond)
	if _, err := c.getDB().Exec(`UPDATE sites SET last_event_at = $2 WHERE id = $1`, site.ID, t1); err != nil {
		t.Fatalf("simulate recovery: %v", err)
	}
	rec, err = c.ListRecoveredInstallSilences(ctx)
	if err != nil {
		t.Fatalf("list recovered: %v", err)
	}
	var found *RecoveredInstallSilence
	for i := range rec {
		if rec[i].Episode.SiteID == site.ID {
			found = &rec[i]
		}
	}
	if found == nil {
		t.Fatalf("site with a newer event was not reported recovered")
	}
	if found.Episode.ID != ep.ID || !found.LastEventAt.Equal(t1) || found.Domain != domain {
		t.Fatalf("recovered row = %+v, want episode %s, last_event_at %v, domain %s", found, ep.ID, t1, domain)
	}

	// Close it at the recovery instant; the episode's length is t1 - t0.
	closed, err := c.CloseInstallSilenceEpisode(ctx, site.ID, t1)
	if err != nil {
		t.Fatalf("close: %v", err)
	}
	if closed == nil || closed.ID != ep.ID || closed.EndedAt == nil || !closed.EndedAt.Equal(t1) || !closed.StartedAt.Equal(t0) {
		t.Fatalf("closed episode = %+v, want id %s, started %v, ended %v", closed, ep.ID, t0, t1)
	}
	// Closing again is not an error and returns nothing — a repeat pass after a
	// close, or a site that recovered before the ledger existed.
	if second, err := c.CloseInstallSilenceEpisode(ctx, site.ID, t1); err != nil || second != nil {
		t.Fatalf("second close = (%+v, %v), want (nil, nil)", second, err)
	}

	// A second silence is a NEW episode keyed on the new start — never a reuse.
	next, err := c.OpenInstallSilenceEpisode(ctx, site.ID, t1)
	if err != nil {
		t.Fatalf("open second episode: %v", err)
	}
	if next.ID == ep.ID || !next.StartedAt.Equal(t1) || next.EndedAt != nil {
		t.Fatalf("second episode = %+v, want a new id started at %v", next, t1)
	}
}
