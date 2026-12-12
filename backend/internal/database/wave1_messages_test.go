//go:build !community

package database_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestWave1MessageLookups runs Wave 1's per-workspace lookups against the migrated schema and checks the rules each
// carries: what counts as a plan end, a renewal, and an open quiet episode.
func TestWave1MessageLookups(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	exec := func(t *testing.T, q string, args ...any) {
		t.Helper()
		if _, err := db.DB().Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	billing := func(t *testing.T, org, set string, args ...any) {
		t.Helper()
		exec(t, `INSERT INTO organization_billing (organization_id, plan_id, subscription_status, created_at, updated_at)
			VALUES ($1, 'free', '', NOW(), NOW()) ON CONFLICT (organization_id) DO NOTHING`, org)
		exec(t, `UPDATE organization_billing SET `+set+` WHERE organization_id = $1`, append([]any{org}, args...)...)
		t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM organization_billing WHERE organization_id = $1`, org) })
	}

	t.Run("a workspace that does not exist", func(t *testing.T) {
		gone := uuid.NewString()
		if _, err := db.GetPlanEnding(ctx, gone); !errors.Is(err, database.ErrNoSuchWorkspace) {
			t.Errorf("GetPlanEnding: %v", err)
		}
		if _, err := db.GetRenewal(ctx, gone); !errors.Is(err, database.ErrNoSuchWorkspace) {
			t.Errorf("GetRenewal: %v", err)
		}
		if _, err := db.ListOpenQuietEpisodes(ctx, gone); !errors.Is(err, database.ErrNoSuchWorkspace) {
			t.Errorf("ListOpenQuietEpisodes: %v", err)
		}
	})

	t.Run("a plan ends: a cancellation on its effective UTC day, a grant on its last day, nothing else", func(t *testing.T) {
		none := dbtesting.SeedOrg(t, db)
		if pe, err := db.GetPlanEnding(ctx, none); err != nil || pe != nil {
			t.Errorf("no billing row: %+v %v", pe, err)
		}
		cancelled := dbtesting.SeedOrg(t, db)
		billing(t, cancelled, `plan_id = 'business', subscription_status = 'active', billing_subscription_id = 'sub_c',
			cancel_at_period_end = TRUE, cancel_effective_at = $2`, time.Date(2026, 11, 30, 23, 30, 0, 0, time.FixedZone("CET", 3600)))
		pe, err := db.GetPlanEnding(ctx, cancelled)
		if err != nil || pe == nil || pe.Reason != database.PlanEndCanceled || !pe.EndsOn.Equal(time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)) {
			t.Errorf("a cancellation effective 30 Nov 22:30 UTC: %+v %v, want canceled on 2026-11-30", pe, err)
		}
		granted := dbtesting.SeedOrg(t, db)
		billing(t, granted, `plan_id = 'business', subscription_status = 'active', billing_subscription_id = '',
			grant_expires_on = '2026-12-31'`)
		if pe, err := db.GetPlanEnding(ctx, granted); err != nil || pe == nil || pe.Reason != database.PlanEndGrant ||
			!pe.EndsOn.Equal(time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)) {
			t.Errorf("a grant ending 31 Dec: %+v %v", pe, err)
		}
		forever := dbtesting.SeedOrg(t, db)
		billing(t, forever, `plan_id = 'business', subscription_status = 'active', billing_subscription_id = ''`)
		renewing := dbtesting.SeedOrg(t, db)
		billing(t, renewing, `plan_id = 'business', subscription_status = 'active', billing_subscription_id = 'sub_r',
			grant_expires_on = '2026-12-31'`)
		for name, org := range map[string]string{"a grant with no end date": forever, "a subscription (an old grant date is not a grant)": renewing} {
			if pe, err := db.GetPlanEnding(ctx, org); err != nil || pe != nil {
				t.Errorf("%s: %+v %v, want no plan end", name, pe, err)
			}
		}
	})

	t.Run("a renewal: a live subscription, not cancelled, with its scheduled change", func(t *testing.T) {
		org := dbtesting.SeedOrg(t, db)
		billing(t, org, `plan_id = 'business', pageview_limit = 100000, subscription_status = 'active', billing_interval = 'year',
			billing_subscription_id = 'sub_r', next_charge_on = '2026-11-19', pending_plan_id = 'business', pending_limit = 50000,
			pending_interval = 'year'`)
		r, err := db.GetRenewal(ctx, org)
		if err != nil || r == nil {
			t.Fatalf("a live yearly subscription: %+v %v", r, err)
		}
		if !r.RenewsOn.Equal(time.Date(2026, 11, 19, 0, 0, 0, 0, time.UTC)) || r.PlanID != "business" || r.PageviewLimit != 100000 ||
			r.Interval != "year" || r.PendingPlanID != "business" || r.PendingLimit != 50000 || r.PendingInterval != "year" {
			t.Errorf("renewal = %+v", r)
		}
		for _, tc := range []struct{ name, set string }{
			{"cancelled at period end (next_charge_on stays)", `cancel_at_period_end = TRUE, cancel_effective_at = NOW() + interval '13 days'`},
			{"past due", `subscription_status = 'past_due'`},
			{"no subscription (a grant)", `billing_subscription_id = ''`},
			{"no charge date", `next_charge_on = NULL`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				o := dbtesting.SeedOrg(t, db)
				billing(t, o, `plan_id = 'business', subscription_status = 'active', billing_interval = 'year',
					billing_subscription_id = 'sub_x', next_charge_on = '2026-11-19'`)
				exec(t, `UPDATE organization_billing SET `+tc.set+` WHERE organization_id = $1`, o)
				if r, err := db.GetRenewal(ctx, o); err != nil || r != nil {
					t.Errorf("%+v %v, want nothing to renew", r, err)
				}
			})
		}
	})

	t.Run("open quiet episodes on live sites, oldest first", func(t *testing.T) {
		org := dbtesting.SeedOrg(t, db)
		older, newer, closed, deleted := dbtesting.SeedSite(t, db, org), dbtesting.SeedSite(t, db, org), dbtesting.SeedSite(t, db, org), dbtesting.SeedSite(t, db, org)
		started := time.Now().UTC().Truncate(time.Second).AddDate(0, 0, -40)
		seen := started.AddDate(0, 0, 14)
		exec(t, `INSERT INTO site_install_episodes (site_id, started_at, opened_at) VALUES ($1, $2, $3), ($4, $5, $3)`,
			newer.ID, started.AddDate(0, 0, 5), seen, older.ID, started)
		exec(t, `INSERT INTO site_install_episodes (site_id, started_at, opened_at, ended_at) VALUES ($1, $2, $3, NOW())`, closed.ID, started, seen)
		exec(t, `INSERT INTO site_install_episodes (site_id, started_at, opened_at) VALUES ($1, $2, $3)`, deleted.ID, started, seen)
		exec(t, `UPDATE sites SET deleted_at = NOW() WHERE id = $1`, deleted.ID)
		eps, err := db.ListOpenQuietEpisodes(ctx, org)
		if err != nil {
			t.Fatal(err)
		}
		if len(eps) != 2 || eps[0].SiteID != older.ID || eps[1].SiteID != newer.ID {
			t.Fatalf("episodes = %+v, want the two open ones on live sites, oldest first (not the closed one, not the deleted site's)", eps)
		}
		if !eps[0].StartedAt.Equal(started) || !eps[0].OpenedAt.Equal(seen) || eps[0].Domain == "" {
			t.Errorf("episode = %+v, want started %v, opened %v and the site's domain", eps[0], started, seen)
		}
	})

	t.Run("integrations: why and when each stopped, and when each first synced", func(t *testing.T) {
		org := dbtesting.SeedOrg(t, db)
		gscSite, bingSite, bunnySite, retrying := dbtesting.SeedSite(t, db, org), dbtesting.SeedSite(t, db, org), dbtesting.SeedSite(t, db, org), dbtesting.SeedSite(t, db, org)
		bunnyKey := dbtesting.SeedSite(t, db, org)
		exec(t, `UPDATE sites SET timezone = 'Europe/Brussels' WHERE id = $1`, gscSite.ID)
		exec(t, `INSERT INTO gsc_connections (site_id, org_id, google_email, gsc_property, encrypted_tokens, status, retry_count)
			VALUES ($1, $2, 'a@example.com', 'sc-domain:a.example', '\x00', 'active', 4), ($3, $2, 'b@example.com', 'sc-domain:b.example', '\x00', 'active', 1)`,
			gscSite.ID, org, retrying.ID)
		exec(t, `INSERT INTO bing_connections (site_id, org_id, site_url, encrypted_api_key, status) VALUES ($1, $2, 'https://b.example/', '\x00', 'active')`, bingSite.ID, org)
		exec(t, `INSERT INTO bunny_connections (site_id, org_id, pull_zone_id, pull_zone_name, encrypted_api_key, status) VALUES ($1, $2, 1, 'zone', '\x00', 'active'), ($3, $2, 2, 'zone2', '\x00', 'active')`, bunnySite.ID, org, bunnyKey.ID)

		// * Search Console's fifth failure is the token refresh: refused credentials. The retrying one failed otherwise.
		if err := db.MarkGSCConnectionAuthFailed(ctx, gscSite.ID, "Google token refresh failed: invalid_grant"); err != nil {
			t.Fatal(err)
		}
		msg := "fetch failed"
		if err := db.UpdateGSCConnectionStatus(ctx, retrying.ID, "error", &msg); err != nil {
			t.Fatal(err)
		}
		if _, err := db.MarkBingSyncFailed(ctx, bingSite.ID, "Bing rejected the API key.", false, true); err != nil {
			t.Fatal(err)
		}
		if err := db.MarkBunnyConnectionParked(ctx, bunnySite.ID, "Failed to decrypt API key.", false); err != nil {
			t.Fatal(err)
		}
		if err := db.MarkBunnyConnectionParked(ctx, bunnyKey.ID, "Failed to fetch CDN statistics: invalid API key", true); err != nil {
			t.Fatal(err)
		}
		stopped, err := db.ListStoppedIntegrations(ctx, org, 5)
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]database.StoppedIntegration{}
		var bunnyRejected *database.StoppedIntegration
		for i, si := range stopped {
			if si.SiteID == bunnyKey.ID {
				bunnyRejected = &stopped[i]
				continue
			}
			got[si.Integration] = si
		}
		if len(stopped) != 4 || got["search_console"].SiteID != gscSite.ID || got["bing"].SiteID != bingSite.ID || got["bunny"].SiteID != bunnySite.ID || bunnyRejected == nil {
			t.Fatalf("stopped = %+v, want Search Console (at its limit), Bing (a rejected key) and two bunny.net, not the retrying one", stopped)
		}
		if !bunnyRejected.KeyRejected {
			t.Errorf("bunny.net refusing the key: %+v, want key rejected", bunnyRejected)
		}
		if !got["search_console"].KeyRejected || !got["bing"].KeyRejected || got["bunny"].KeyRejected {
			t.Errorf("key rejected: gsc %v, bing %v, bunny %v; want true, true, false (an unreadable key is not bunny.net refusing it)",
				got["search_console"].KeyRejected, got["bing"].KeyRejected, got["bunny"].KeyRejected)
		}
		if got["search_console"].Timezone != "Europe/Brussels" || got["bunny"].StoppedAt.IsZero() || time.Since(got["bunny"].StoppedAt) > time.Minute {
			t.Errorf("gsc %+v, bunny %+v: the site's zone, and bunny.net's park instant", got["search_console"], got["bunny"])
		}
		var kind *string
		if err := db.DB().QueryRow(`SELECT failure_kind FROM gsc_connections WHERE site_id = $1`, retrying.ID).Scan(&kind); err != nil || kind == nil || *kind != "other" {
			t.Errorf("a failure that is not a refused credential: failure_kind %v %v, want other", kind, err)
		}

		// * A success clears the cause and the park, and the first one stamps first_synced_at, once.
		if err := db.UpdateBingConnectionSynced(ctx, bingSite.ID); err != nil {
			t.Fatal(err)
		}
		if err := db.UpdateBunnyConnectionSynced(ctx, bunnySite.ID, nil); err != nil {
			t.Fatal(err)
		}
		if err := db.UpdateGSCConnectionSynced(ctx, gscSite.ID, nil); err != nil {
			t.Fatal(err)
		}
		var bingFirst, bunnyFirst, parked *time.Time
		var bingKind, bunnyKind, gscKind *string
		if err := db.DB().QueryRow(`SELECT b.first_synced_at, b.failure_kind, n.first_synced_at, n.failure_kind, n.parked_at, g.failure_kind
			  FROM bing_connections b, bunny_connections n, gsc_connections g WHERE b.site_id = $1 AND n.site_id = $2 AND g.site_id = $3`,
			bingSite.ID, bunnySite.ID, gscSite.ID).Scan(&bingFirst, &bingKind, &bunnyFirst, &bunnyKind, &parked, &gscKind); err != nil {
			t.Fatal(err)
		}
		if bingFirst == nil || bunnyFirst == nil || bingKind != nil || bunnyKind != nil || parked != nil || gscKind != nil {
			t.Errorf("after a success: bing first %v kind %v, bunny first %v kind %v parked %v, gsc kind %v; want both first syncs, no cause, no park",
				bingFirst, bingKind, bunnyFirst, bunnyKind, parked, gscKind)
		}
		first := *bingFirst
		exec(t, `UPDATE bing_connections SET first_synced_at = first_synced_at - interval '1 day' WHERE site_id = $1`, bingSite.ID)
		if err := db.UpdateBingConnectionSynced(ctx, bingSite.ID); err != nil {
			t.Fatal(err)
		}
		var again time.Time
		if err := db.DB().QueryRow(`SELECT first_synced_at FROM bing_connections WHERE site_id = $1`, bingSite.ID).Scan(&again); err != nil || !again.Equal(first.Add(-24*time.Hour)) {
			t.Errorf("a later sync moved first_synced_at to %v (%v), want it kept at %v", again, err, first.Add(-24*time.Hour))
		}
		// * Connecting Bing again to the same property keeps the connection and its first sync: that data was announced.
		if outcome, _, err := db.ConnectBingConnection(ctx, &database.BingConnection{SiteID: bingSite.ID, OrgID: org, SiteURL: "https://b.example/", EncryptedAPIKey: []byte{1}}); err != nil || outcome != database.ConnectAgain {
			t.Fatalf("connect again: outcome %q, err %v", outcome, err)
		}
		var kept *time.Time
		if err := db.DB().QueryRow(`SELECT first_synced_at FROM bing_connections WHERE site_id = $1`, bingSite.ID).Scan(&kept); err != nil || kept == nil || !kept.Equal(first.Add(-24*time.Hour)) {
			t.Errorf("after connecting again first_synced_at = %v %v, want it kept at %v", kept, err, first.Add(-24*time.Hour))
		}
		// * Another property is a new connection, with no first sync yet.
		if outcome, _, err := db.ConnectBingConnection(ctx, &database.BingConnection{SiteID: bingSite.ID, OrgID: org, SiteURL: "https://www.b.example/", EncryptedAPIKey: []byte{1}}); err != nil || outcome != database.ConnectSwitched {
			t.Fatalf("connect another property: outcome %q, err %v", outcome, err)
		}
		var reset *time.Time
		if err := db.DB().QueryRow(`SELECT first_synced_at FROM bing_connections WHERE site_id = $1`, bingSite.ID).Scan(&reset); err != nil || reset != nil {
			t.Errorf("after connecting another property first_synced_at = %v %v, want none", reset, err)
		}

		// * Ready: the first syncs since a moment, with the range of days stored; none stored is a zero range.
		exec(t, `INSERT INTO bunny_data (site_id, date) VALUES ($1, '2026-01-02'), ($1, '2026-11-05')`, bunnySite.ID)
		exec(t, `UPDATE gsc_connections SET gsc_daily_backfilled_at = NOW() WHERE site_id = $1`, gscSite.ID)
		ready, err := db.ListReadyIntegrations(ctx, org, time.Now().Add(-time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		byKind := map[string]database.ReadyIntegration{}
		for _, ri := range ready {
			byKind[ri.Integration] = ri
		}
		if len(ready) != 2 {
			t.Fatalf("ready = %+v, want Search Console and bunny.net (Bing moved to another property and has not synced)", ready)
		}
		if b := byKind["bunny"]; !b.From.Equal(time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)) || !b.To.Equal(time.Date(2026, 11, 5, 0, 0, 0, 0, time.UTC)) || b.ConnectedAt.IsZero() {
			t.Errorf("bunny.net = %+v, want 2026-01-02 to 2026-11-05 and its connection time", b)
		}
		if g := byKind["search_console"]; !g.From.IsZero() || !g.To.IsZero() {
			t.Errorf("Search Console with no stored day = %+v, want a zero range", g)
		}
		if later, err := db.ListReadyIntegrations(ctx, org, time.Now().Add(time.Hour)); err != nil || len(later) != 0 {
			t.Errorf("ready since an hour from now = %+v %v, want none", later, err)
		}
	})

	t.Run("a grant ends on its own only after its end was announced, for that end day", func(t *testing.T) {
		now := time.Date(2026, 12, 1, 0, 30, 0, 0, time.UTC) // the first half hour after a grant whose last day was 30 Nov
		free := database.FreeEntitlements{PlanID: "free", PageviewLimit: 5000}
		grant := func(t *testing.T, lastDay string) string {
			o := dbtesting.SeedOrg(t, db)
			billing(t, o, `plan_id = 'business', pageview_limit = 100000, subscription_status = 'active', billing_interval = 'year',
				billing_subscription_id = '', grant_expires_on = $2::date`, lastDay)
			return o
		}
		noticed, unnoticed, redated, notYet := grant(t, "2026-11-30"), grant(t, "2026-11-30"), grant(t, "2026-11-30"), grant(t, "2026-12-01")
		for _, o := range []string{noticed, redated} {
			if err := db.MarkGrantEndNoticed(ctx, o, time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)); err != nil {
				t.Fatal(err)
			}
		}
		if err := db.MarkGrantEndNoticed(ctx, notYet, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)); err != nil {
			t.Fatal(err)
		}
		// * Extended after its notice: the notice was for the old date, so it no longer ends.
		exec(t, `UPDATE organization_billing SET grant_expires_on = '2027-01-31' WHERE organization_id = $1`, redated)
		// * A notice for a date the grant does not have marks nothing.
		if err := db.MarkGrantEndNoticed(ctx, unnoticed, time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)); err != nil {
			t.Fatal(err)
		}
		var stamp *time.Time
		if err := db.DB().QueryRow(`SELECT grant_end_notice_for FROM organization_billing WHERE organization_id = $1`, unnoticed).Scan(&stamp); err != nil || stamp != nil {
			t.Errorf("a notice for a date the grant does not have: %v %v, want no stamp", stamp, err)
		}
		ended, err := db.EndNoticedGrants(ctx, now, free)
		if err != nil {
			t.Fatal(err)
		}
		mine := map[string]time.Time{}
		for _, g := range ended {
			mine[g.OrganizationID] = g.LastDay
		}
		if len(mine) != 1 || !mine[noticed].Equal(time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)) {
			t.Fatalf("ended = %+v, want only the noticed grant past its last day (not the unnoticed, the re-dated or the one ending today)", ended)
		}
		var plan, status string
		var limit int64
		if err := db.DB().QueryRow(`SELECT plan_id, subscription_status, pageview_limit FROM organization_billing WHERE organization_id = $1`, noticed).
			Scan(&plan, &status, &limit); err != nil || plan != "free" || status != "canceled" || limit != 5000 {
			t.Errorf("the ended grant: %s %s %d %v, want free, canceled, 5000", plan, status, limit, err)
		}
		if n, err := db.CountExpiredGrants(ctx, now); err != nil || n < 1 {
			t.Errorf("the unnoticed grant past its end is still counted for a human: %d %v", n, err)
		}
		if again, err := db.EndNoticedGrants(ctx, now, free); err != nil || len(again) != 0 {
			t.Errorf("a second pass ended %+v %v, want nothing (idempotent)", again, err)
		}
		// * The grant ending on 1 Dec ends at the first pass of 2 Dec, not before.
		if later, err := db.EndNoticedGrants(ctx, time.Date(2026, 12, 2, 0, 0, 1, 0, time.UTC), free); err != nil || len(later) != 1 || later[0].OrganizationID != notYet {
			t.Errorf("on 2 Dec: %+v %v, want the grant whose last day was 1 Dec", later, err)
		}
	})
	t.Run("a payment failure: past due with its failed instant, nothing else", func(t *testing.T) {
		failedAt := time.Now().UTC().Truncate(time.Second).AddDate(0, 0, -10)
		late := dbtesting.SeedOrg(t, db)
		billing(t, late, `plan_id = 'business', subscription_status = 'past_due', billing_subscription_id = 'sub_p', payment_failed_at = $2`, failedAt)
		if pf, err := db.GetPaymentFailure(ctx, late); err != nil || pf == nil || !pf.FailedAt.Equal(failedAt) {
			t.Errorf("past due: %+v %v, want failed at %v", pf, err, failedAt)
		}
		for name, set := range map[string]string{
			"cured (active again)":    `subscription_status = 'active', payment_failed_at = NULL`,
			"past due with no record": `subscription_status = 'past_due', payment_failed_at = NULL`,
			"dunned out (canceled)":   `subscription_status = 'canceled'`,
		} {
			o := dbtesting.SeedOrg(t, db)
			billing(t, o, `plan_id = 'business', subscription_status = 'past_due', billing_subscription_id = 'sub_q', payment_failed_at = NOW()`)
			exec(t, `UPDATE organization_billing SET `+set+` WHERE organization_id = $1`, o)
			if pf, err := db.GetPaymentFailure(ctx, o); err != nil || pf != nil {
				t.Errorf("%s: %+v %v, want none", name, pf, err)
			}
		}
		if _, err := db.GetPaymentFailure(ctx, uuid.NewString()); !errors.Is(err, database.ErrNoSuchWorkspace) {
			t.Errorf("a workspace that does not exist: %v", err)
		}
	})
}
