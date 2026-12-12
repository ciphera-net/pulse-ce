package database_test

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// TestListSegmentFacts runs every fact query against the migrated schema (one wrong column stops the whole feed: the
// facts or nothing), then checks the facts whose rules are more than a plain count.
func TestListSegmentFacts(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	exec := func(t *testing.T, q string, args ...any) {
		t.Helper()
		if _, err := db.DB().Exec(q, args...); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	facts := func(t *testing.T, org string) database.SegmentFacts {
		t.Helper()
		all, err := db.ListSegmentFacts(ctx, now, 5)
		if err != nil {
			t.Fatalf("the fact queries do not run against the schema: %v", err)
		}
		if f, ok := all[org]; ok {
			return *f
		}
		return database.SegmentFacts{}
	}
	billing := func(t *testing.T, org, set string, args ...any) {
		t.Helper()
		exec(t, `INSERT INTO organization_billing (organization_id, plan_id, subscription_status, created_at, updated_at)
			VALUES ($1, 'free', '', NOW(), NOW()) ON CONFLICT (organization_id) DO NOTHING`, org)
		exec(t, `UPDATE organization_billing SET `+set+` WHERE organization_id = $1`, append([]any{org}, args...)...)
		t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM organization_billing WHERE organization_id = $1`, org) })
	}

	t.Run("a grant: a paid plan, active, no Mollie subscription; its plan ends the day after its last day", func(t *testing.T) {
		org := dbtesting.SeedOrg(t, db)
		billing(t, org, `plan_id = 'business', subscription_status = 'active', billing_interval = 'year',
			billing_subscription_id = '', grant_expires_on = '2026-11-30'`)
		f := facts(t, org)
		if !f.Grant || f.SubscriptionStatus != "active" || f.BillingInterval != "year" {
			t.Errorf("grant %v, status %q, interval %q", f.Grant, f.SubscriptionStatus, f.BillingInterval)
		}
		if f.PlanEndsAt == nil || !f.PlanEndsAt.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)) {
			t.Errorf("plan ends %v, want 2026-12-01 (the first day without the grant)", f.PlanEndsAt)
		}
	})

	t.Run("a subscription cancelled at period end, and a past-due one, are not grants", func(t *testing.T) {
		org := dbtesting.SeedOrg(t, db)
		ends := time.Date(2026, 11, 30, 2, 50, 0, 0, time.UTC)
		billing(t, org, `plan_id = 'business', subscription_status = 'active', billing_subscription_id = 'sub_x',
			cancel_at_period_end = TRUE, cancel_effective_at = $2, next_charge_on = '2026-11-30'`, ends)
		if f := facts(t, org); f.Grant || f.PlanEndsAt == nil || !f.PlanEndsAt.Equal(ends) || f.RenewsOn != nil {
			t.Errorf("grant %v, plan ends %v (want %v), renews %v (want none: it will not renew)", f.Grant, f.PlanEndsAt, ends, f.RenewsOn)
		}
		renewing := dbtesting.SeedOrg(t, db)
		billing(t, renewing, `plan_id = 'business', subscription_status = 'active', billing_interval = 'year',
			billing_subscription_id = 'sub_r', next_charge_on = '2026-11-30'`)
		if f := facts(t, renewing); f.RenewsOn == nil || !f.RenewsOn.Equal(time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)) {
			t.Errorf("a live yearly subscription: renews %v, want 2026-11-30", f.RenewsOn)
		}
		granted := dbtesting.SeedOrg(t, db)
		billing(t, granted, `plan_id = 'business', subscription_status = 'active', billing_interval = 'year',
			billing_subscription_id = '', next_charge_on = '2026-11-30'`)
		if f := facts(t, granted); !f.Grant || f.RenewsOn != nil {
			t.Errorf("a grant with a charge date: grant %v, renews %v (want none: nothing charges a grant)", f.Grant, f.RenewsOn)
		}
		late := dbtesting.SeedOrg(t, db)
		billing(t, late, `plan_id = 'business', subscription_status = 'past_due', billing_subscription_id = 'sub_y',
			payment_failed_at = $2`, now.Add(-48*time.Hour))
		if f := facts(t, late); f.Grant || f.SubscriptionStatus != "past_due" || f.PaymentFailedAt == nil || f.PlanEndsAt != nil {
			t.Errorf("past due: %+v", f)
		}
	})

	t.Run("an integration is stopped only after its last retry; bunny.net when in error", func(t *testing.T) {
		org := dbtesting.SeedOrg(t, db)
		parked, retrying, bing, bunny := dbtesting.SeedSite(t, db, org), dbtesting.SeedSite(t, db, org), dbtesting.SeedSite(t, db, org), dbtesting.SeedSite(t, db, org)
		last := now.Add(-3 * time.Hour)
		exec(t, `INSERT INTO gsc_connections (site_id, org_id, google_email, gsc_property, encrypted_tokens, status, retry_count, last_attempt_at, gsc_daily_backfilled_at)
			VALUES ($1, $2, 'a@example.com', 'sc-domain:a.example', '\x00', 'error', 5, $3, $4)`, parked.ID, org, last, now.Add(-72*time.Hour))
		exec(t, `INSERT INTO gsc_connections (site_id, org_id, google_email, gsc_property, encrypted_tokens, status, retry_count)
			VALUES ($1, $2, 'b@example.com', 'sc-domain:b.example', '\x00', 'error', 2)`, retrying.ID, org)
		exec(t, `INSERT INTO bing_connections (site_id, org_id, site_url, encrypted_api_key, status, retry_count, last_attempt_at)
			VALUES ($1, $2, 'https://c.example/', '\x00', 'error', 5, $3)`, bing.ID, org, last)
		exec(t, `INSERT INTO bunny_connections (site_id, org_id, pull_zone_id, pull_zone_name, encrypted_api_key, status)
			VALUES ($1, $2, 1, 'zone', '\x00', 'error')`, bunny.ID, org)
		f := facts(t, org)
		if f.GSCConnections != 2 || f.GSCStopped != 1 || f.GSCStoppedSince == nil || !f.GSCStoppedSince.Equal(last) || f.GSCReadyAt == nil {
			t.Errorf("search console: %d connected, %d stopped since %v, ready %v; want 2, 1 (the retrying one is not stopped), %v",
				f.GSCConnections, f.GSCStopped, f.GSCStoppedSince, f.GSCReadyAt, last)
		}
		if f.BingConnections != 1 || f.BingStopped != 1 || f.BunnyConnections != 1 || f.BunnyStopped != 1 {
			t.Errorf("bing %d/%d, bunny %d/%d", f.BingConnections, f.BingStopped, f.BunnyConnections, f.BunnyStopped)
		}
		if f.BingReadyAt != nil || f.BunnyReadyAt != nil {
			t.Errorf("never synced: bing ready %v, bunny ready %v, want none", f.BingReadyAt, f.BunnyReadyAt)
		}
		bingFirst, bunnyFirst := now.Add(-2*time.Hour), now.Add(-time.Hour)
		exec(t, `UPDATE bing_connections SET first_synced_at = $1 WHERE site_id = $2`, bingFirst, bing.ID)
		exec(t, `UPDATE bunny_connections SET first_synced_at = $1 WHERE site_id = $2`, bunnyFirst, bunny.ID)
		if f := facts(t, org); f.BingReadyAt == nil || !f.BingReadyAt.Equal(bingFirst) || f.BunnyReadyAt == nil || !f.BunnyReadyAt.Equal(bunnyFirst) {
			t.Errorf("first syncs: bing %v (want %v), bunny %v (want %v)", f.BingReadyAt, bingFirst, f.BunnyReadyAt, bunnyFirst)
		}
	})

	t.Run("a workspace nobody has visited counts from the start of recording, or from its newest joining", func(t *testing.T) {
		before := dbtesting.SeedOrg(t, db)
		owner := dbtesting.SeedOrgMember(t, db, before, "owner")
		exec(t, `UPDATE organization_members SET joined_at = '2026-08-01T10:00:00Z', last_active_at = NULL WHERE organization_id = $1 AND user_id = $2`, before, owner)
		if f := facts(t, before); f.LastDashboardAt == nil || !f.LastDashboardAt.Equal(database.MemberVisitsRecordedSince) {
			t.Errorf("joined before recording, never seen: last dashboard %v, want %v (no visit recorded since then)", f.LastDashboardAt, database.MemberVisitsRecordedSince)
		}
		after := dbtesting.SeedOrg(t, db)
		joiner := dbtesting.SeedOrgMember(t, db, after, "owner")
		joined := now.Add(-2 * time.Hour)
		exec(t, `UPDATE organization_members SET joined_at = $1, last_active_at = NULL WHERE organization_id = $2 AND user_id = $3`, joined, after, joiner)
		if f := facts(t, after); f.LastDashboardAt == nil || !f.LastDashboardAt.Equal(joined) {
			t.Errorf("joined after recording began, never seen: last dashboard %v, want its joining %v", f.LastDashboardAt, joined)
		}
		seen := now.Add(-time.Hour)
		exec(t, `UPDATE organization_members SET last_active_at = $1 WHERE organization_id = $2 AND user_id = $3`, seen, after, joiner)
		if f := facts(t, after); f.LastDashboardAt == nil || !f.LastDashboardAt.Equal(seen) {
			t.Errorf("a recorded visit after joining: last dashboard %v, want %v", f.LastDashboardAt, seen)
		}
	})

	t.Run("members, live keys, monitors, open episodes, goals and verification", func(t *testing.T) {
		org := dbtesting.SeedOrg(t, db)
		active := dbtesting.SeedOrgMember(t, db, org, "owner")
		dbtesting.SeedOrgMember(t, db, org, "member")
		exec(t, `UPDATE organization_members SET last_active_at = $1 WHERE organization_id = $2 AND user_id = $3`, now.Add(-time.Hour), org, active)
		exec(t, `INSERT INTO api_keys (organization_id, created_by_user_id, name, key_hash, key_prefix, key_last4, role_id, expires_at, scope_all_sites, site_ids)
			SELECT $1, $2, k.name, k.hash, 'pulse_sk_test', k.last4, r.id, $3, TRUE, '{}'::uuid[]
			  FROM (VALUES ('k1', decode(md5(random()::text), 'hex'), 'aaaa'), ('k2', decode(md5(random()::text), 'hex'), 'bbbb')) AS k(name, hash, last4),
			       organization_roles r WHERE r.organization_id = $1 AND r.slug = 'member'`,
			org, active, now.Add(24*time.Hour))
		t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM api_keys WHERE organization_id = $1`, org) })
		exec(t, `UPDATE api_keys SET revoked_at = NOW() WHERE organization_id = $1 AND name = 'k2'`, org)

		site, quiet := dbtesting.SeedSite(t, db, org), dbtesting.SeedSite(t, db, org)
		exec(t, `UPDATE sites SET last_event_at = $1, is_verified = TRUE WHERE id = $2`, now.Add(-time.Hour), site.ID)
		cert := now.Add(10 * 24 * time.Hour)
		exec(t, `INSERT INTO uptime_monitors (site_id, name, url, last_status, tls_expires_at) VALUES ($1, 'up', 'https://u.example', 'up', $2), ($1, 'down', 'https://d.example', 'down', NULL)`,
			site.ID, cert)
		exec(t, `INSERT INTO site_rejection_episodes (site_id, causes, ended_at) VALUES ($1, '{rate_limited}', NOW())`, site.ID)
		since := now.Add(-20 * 24 * time.Hour)
		exec(t, `INSERT INTO site_install_episodes (site_id, started_at) VALUES ($1, $2)`, quiet.ID, since)
		exec(t, `INSERT INTO org_audit_log (id, org_id, action, resource_type, occurred_at) VALUES (gen_random_uuid(), $1, 'subscription_plan_changed', 'subscription', $2)`, org, now.Add(-time.Hour))

		f := facts(t, org)
		if f.Members != 2 || f.MembersActive30d != 1 || f.LastDashboardAt == nil || f.APIKeys != 1 {
			t.Errorf("members %d, active %d, last %v, live keys %d; want 2, 1, set, 1 (the revoked key is not live)", f.Members, f.MembersActive30d, f.LastDashboardAt, f.APIKeys)
		}
		if f.UptimeMonitors != 2 || f.MonitorsDown != 1 || f.CertExpiresAt == nil || !f.CertExpiresAt.Equal(cert) {
			t.Errorf("monitors %d, down %d, certificate %v (want %v)", f.UptimeMonitors, f.MonitorsDown, f.CertExpiresAt, cert)
		}
		if f.EventsRejectedOpen || !f.InstallQuietOpen || f.InstallQuietSince == nil || !f.InstallQuietSince.Equal(since) {
			t.Errorf("rejected open %v (it ended), quiet %v since %v", f.EventsRejectedOpen, f.InstallQuietOpen, f.InstallQuietSince)
		}
		if f.SitesUnverified != 1 || f.SitesTrafficNoGoals != 1 || f.PlanChangedAt == nil {
			t.Errorf("unverified %d, traffic without goals %d, plan changed %v", f.SitesUnverified, f.SitesTrafficNoGoals, f.PlanChangedAt)
		}
		exec(t, `INSERT INTO goals (id, site_id, name, event_name) VALUES (gen_random_uuid(), $1, 'Signup', 'signup')`, site.ID)
		if f := facts(t, org); f.Goals != 1 || f.SitesTrafficNoGoals != 0 {
			t.Errorf("after a goal: goals %d, traffic without goals %d", f.Goals, f.SitesTrafficNoGoals)
		}
	})
}
