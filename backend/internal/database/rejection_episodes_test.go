package database

import (
	"context"
	"testing"
)

// The episode ledger behind the customer-facing "some of your events were not
// counted" notifier (migration 184). What it has to guarantee, each pinned:
//   - opening is idempotent, and NEITHER started_at NOR causes move on a repeat
//     pass — started_at is the dedup key's episode component and causes are what
//     the card already said;
//   - closing returns the episode once and nil afterwards, so two replicas
//     racing a pass is not an error;
//   - a second run of trouble after a clear is a NEW episode with a new start,
//     or a site that recovers and re-offends is silently suppressed forever;
//   - the CHECK constraint refuses an internal reason slug, so the database is
//     the third gate behind the Go mapping and Iris's schema enum.
func TestRejectionEpisodeLifecycle(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	orgID := seedOrg(t, c)
	site := seedSite(t, c, orgID)

	// ── open ────────────────────────────────────────────────────────────────
	ep, err := c.OpenRejectionEpisode(ctx, site.ID, []string{"plan_ceiling", "outdated_script"})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if ep.SiteID != site.ID || ep.EndedAt != nil {
		t.Fatalf("opened episode = %+v, want site %s and no end", ep, site.ID)
	}
	if len(ep.Causes) != 2 || ep.Causes[0] != "plan_ceiling" || ep.Causes[1] != "outdated_script" {
		t.Fatalf("causes = %v, want [plan_ceiling outdated_script] in order", ep.Causes)
	}
	if ep.StartedAt.IsZero() {
		t.Fatal("started_at was not defaulted")
	}
	first := ep.StartedAt

	// ── idempotent, and NOTHING moves ───────────────────────────────────────
	// A later pass finds a DIFFERENT cause set. The episode must come back
	// unchanged: the card has already been sent saying the original set, and
	// rewriting the row would make the ledger disagree with the notification.
	again, err := c.OpenRejectionEpisode(ctx, site.ID, []string{"rate_limited"})
	if err != nil {
		t.Fatalf("re-open: %v", err)
	}
	if !again.StartedAt.Equal(first) {
		t.Errorf("started_at moved on a repeat pass: %v then %v — every pass would mint a new dedup key", first, again.StartedAt)
	}
	if again.ID != ep.ID {
		t.Errorf("a second episode was opened while one was already open: %s then %s", ep.ID, again.ID)
	}
	if len(again.Causes) != 2 {
		t.Errorf("causes were rewritten to %v — the card said the original set", again.Causes)
	}

	// ── it is listed as open, with its site ─────────────────────────────────
	open, err := c.ListOpenRejectionEpisodes(ctx)
	if err != nil {
		t.Fatalf("list open: %v", err)
	}
	var found bool
	for _, p := range open {
		if p.Episode.SiteID == site.ID {
			found = true
			if p.Site.ID != site.ID {
				t.Errorf("the joined site id is %q, want %q", p.Site.ID, site.ID)
			}
			// seedSite returns only ID and OrganizationID, so the domain is read
			// back from the row rather than assumed — the expectation that was
			// wrong in the install-episode test's first draft.
			var domain string
			if err := c.getDB().QueryRow(`SELECT domain FROM sites WHERE id = $1`, site.ID).Scan(&domain); err != nil {
				t.Fatalf("read seeded domain: %v", err)
			}
			if p.Site.Domain != domain {
				t.Errorf("joined domain %q, want %q", p.Site.Domain, domain)
			}
		}
	}
	if !found {
		t.Error("the open episode was not listed")
	}

	// ── close, once ─────────────────────────────────────────────────────────
	closed, err := c.CloseRejectionEpisode(ctx, site.ID)
	if err != nil {
		t.Fatalf("close: %v", err)
	}
	if closed == nil || closed.EndedAt == nil {
		t.Fatalf("close returned %+v, want the episode with an end", closed)
	}
	if !closed.StartedAt.Equal(first) {
		t.Errorf("started_at changed on close: %v", closed.StartedAt)
	}

	// A second close is nil, nil — two replicas doing the same correct thing.
	nothing, err := c.CloseRejectionEpisode(ctx, site.ID)
	if err != nil {
		t.Fatalf("second close errored: %v", err)
	}
	if nothing != nil {
		t.Errorf("second close returned %+v, want nil", nothing)
	}

	// ── a second run of trouble is a NEW episode ────────────────────────────
	second, err := c.OpenRejectionEpisode(ctx, site.ID, []string{"rate_limited"})
	if err != nil {
		t.Fatalf("re-offend: %v", err)
	}
	if second.ID == ep.ID {
		t.Error("the closed episode was reopened instead of a new one being created")
	}
	if second.StartedAt.Equal(first) {
		t.Error("the second episode shares the first's start — its card would be deduped away")
	}
	if len(second.Causes) != 1 || second.Causes[0] != "rate_limited" {
		t.Errorf("second episode causes = %v, want [rate_limited]", second.Causes)
	}
}

// TestRejectionEpisodeRefusesInternalSlugs pins the database as the third gate.
// The Go mapping collapses the taxonomy and Iris's payload schema declares an
// enum; this is what stops a row being written by hand, by a migration, or by a
// future caller that skipped both.
func TestRejectionEpisodeRefusesInternalSlugs(t *testing.T) {
	c := testDB(t)
	ctx := context.Background()
	orgID := seedOrg(t, c)
	site := seedSite(t, c, orgID)

	for _, slug := range []string{"quarantined", "over_hard_ceiling", "session_dedup", "site_rate_limit"} {
		if _, err := c.OpenRejectionEpisode(ctx, site.ID, []string{slug}); err == nil {
			t.Errorf("the ledger accepted the internal reason %q", slug)
			_, _ = c.CloseRejectionEpisode(ctx, site.ID)
		}
	}
	// And an empty set, which would mean "rejected, for no reason".
	if _, err := c.OpenRejectionEpisode(ctx, site.ID, []string{}); err == nil {
		t.Error("the ledger accepted an episode with no causes")
		_, _ = c.CloseRejectionEpisode(ctx, site.ID)
	}
}
