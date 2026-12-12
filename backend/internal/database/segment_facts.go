package database

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// SegmentFacts are the facts the lifecycle feed sends Dittofeed for its segments, the plan's groups G2 to G9
// (plan an internal note, "Segment facts", ruled 05-11-2026). Counts,
// instants and closed words only: no name, domain, address or person id. Site-level facts count the workspace's live,
// non-demo sites, the feed's own definition. Monthly usage, pageviews and custom events live in ClickHouse and are not
// here yet; a PageSpeed drop is computed on the fly and stored nowhere.
type SegmentFacts struct {
	// G2 billing, from organization_billing. SubscriptionStatus is "" when the workspace has no billing row or never
	// subscribed. Grant is a plan Ciphera granted: a paid plan, active, with no Mollie subscription (AdminGrantPlan
	// writes exactly that; its end date may be absent). PlanEndsAt is when the workspace moves to the free plan: the
	// cancellation's effective instant when it cancels at period end, else the day after the grant's last day.
	// RenewsOn is the next charge of a subscription that will renew: a Mollie subscription, active, not cancelled at
	// period end (ApplyCancelAtPeriodEnd keeps next_charge_on, so the date alone would announce a renewal that will
	// not happen; a grant has no subscription).
	SubscriptionStatus string
	BillingInterval    string
	Grant              bool
	PlanEndsAt         *time.Time
	RenewsOn           *time.Time
	PaymentFailedAt    *time.Time
	// CardExpiresBeforeRenewal is the card's last valid day (card_expires_on, migration 259) when it falls before
	// RenewsOn, so the renewal's charge would fail (GetCardExpiring's definition); nil otherwise.
	CardExpiresBeforeRenewal *time.Time
	// OpenOfferAcceptBy is the last day (00:00 UTC) to accept the workspace's open billing offer, while that day has not
	// passed (billing.IsOfferExpired's rule: the whole day is still open); nil without an open, unexpired offer.
	OpenOfferAcceptBy *time.Time

	// G3 integrations, per provider: connections on live sites, how many are stopped (Search Console and Bing: in
	// error after their last retry; bunny.net: in error, as it parks only on a rejected key), since when (the newest
	// stopped row's last attempt; bunny.net records none), and when the newest first sync completed (Search Console's
	// first full backfill; Bing's and bunny.net's first_synced_at, migration 251).
	GSCConnections   int
	GSCStopped       int
	GSCStoppedSince  *time.Time
	GSCReadyAt       *time.Time
	BingConnections  int
	BingStopped      int
	BingStoppedSince *time.Time
	BingReadyAt      *time.Time
	BunnyConnections int
	BunnyStopped     int
	BunnyReadyAt     *time.Time

	// G4 team and access. Members counts organization_members; MembersActive30d those whose last authenticated
	// request (last_active_at, touched at most every 5 minutes) is within 30 days. LastDashboardAt is the latest
	// instant a member opened, or may have opened, the dashboard: the newest recorded request, the newest joining
	// (creating or joining a workspace happens there) or MemberVisitsRecordedSince, whichever is latest. So a
	// workspace nobody has visited since recording began counts from then, rather than having no date and dropping
	// out of every "nobody looked" segment. APIKeys and AIAssistants count live keys and live MCP grants (not revoked,
	// not expired).
	Members          int
	MembersActive30d int
	LastDashboardAt  *time.Time
	APIKeys          int
	AIAssistants     int

	// G5 health, on live sites: enabled uptime monitors whose last check was down, the soonest TLS expiry among
	// enabled monitors, open episodes (events rejected, install quiet, with the oldest quiet episode's start), and
	// imports that failed in the last 7 days. No traffic-fell fact: the traffic watcher is being decommissioned
	// (ruling 05-11-2026), so its episodes table stops being written.
	MonitorsDown       int
	CertExpiresAt      *time.Time
	EventsRejectedOpen bool
	InstallQuietOpen   bool
	InstallQuietSince  *time.Time
	ImportsFailed7d    int

	// G7 product use, counts on live sites.
	Goals            int
	Funnels          int
	UptimeMonitors   int
	PageSpeedSites   int
	ReportSchedules  int
	ImportsDone      int
	PublicDashboards int
	ReportLinks      int

	// G8 and G9. PlanChangedAt is the newest plan change org_audit_log holds (a user's plan change or an operator's
	// grant; a checkout completed by webhook is not logged there). SitesUnverified counts live sites never verified;
	// SitesTrafficNoGoals live sites with an event in the last 30 days and no goal.
	PlanChangedAt       *time.Time
	SitesUnverified     int
	SitesTrafficNoGoals int

	// G4, G10 and G7 from the measurement tables (migration 261). UsagePct is the usage checker's last measurement in
	// whole per cent of the plan limit, nil when none was taken in the last UsageFactFreshness (two missed six-hourly
	// checks) or when the billing window it measured has ended, so a stale number never holds a workspace in "80%".
	// Pageviews30d and CustomEvents30d are the daily traffic pass's sums over the live sites' last 30 days (custom
	// events: what Pulse measured, never an imported part), nil when none was taken in the last TrafficFactFreshness.
	UsagePct        *int
	Pageviews30d    *int64
	CustomEvents30d *int64
	// G12: how many members Pulse's email is not reaching (Iris, read by the daily traffic pass), nil when the last
	// read is older than TrafficFactFreshness.
	MembersUnreachable *int
}

// How old a measurement may be and still be a fact (ListSegmentFacts): two missed runs of the job that writes it.
const (
	UsageFactFreshness   = 12 * time.Hour
	TrafficFactFreshness = 48 * time.Hour
)

// MemberVisitsRecordedSince is when organization_members.last_active_at began recording (migration 196, applied in
// production 26-09-2026 14:22:50 UTC). No visit before it was recorded, so a member with none recorded has not opened
// the dashboard since then, or since joining if that came later.
var MemberVisitsRecordedSince = time.Date(2026, 9, 26, 14, 22, 50, 0, time.UTC)

// ListSegmentFacts returns every workspace's segment facts, keyed by organization id; a workspace with nothing to
// report is absent (its facts are the zero value). now is the clock the time windows read, so a test controls them;
// gscMaxRetries is the Search Console syncer's own limit (gsc.MaxRetries), passed in so "stopped" has one definition.
func (c *Client) ListSegmentFacts(ctx context.Context, now time.Time, gscMaxRetries int) (map[string]*SegmentFacts, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	facts := map[string]*SegmentFacts{}
	of := segmentFactsOf(facts)
	const live = segmentFactsLiveSites

	queries := []segmentFactQuery{
		billingFactQuery(of),
		offerFactQuery(of),
		integrationFactQuery(of, gscMaxRetries),
		{"members", `
			SELECT organization_id, count(*), count(*) FILTER (WHERE last_active_at >= $1::timestamptz - interval '30 days'),
			       GREATEST(max(last_active_at), max(joined_at), $2::timestamptz)
			  FROM organization_members GROUP BY organization_id`, []any{now, MemberVisitsRecordedSince},
			func(rows *sql.Rows) error {
				var org string
				var n, active int
				var last sql.NullTime
				if err := rows.Scan(&org, &n, &active, &last); err != nil {
					return err
				}
				f := of(org)
				f.Members, f.MembersActive30d, f.LastDashboardAt = n, active, nullTimePtr(last)
				return nil
			}},
		{"access", `
			SELECT organization_id, 'key', count(*) FROM api_keys
			 WHERE revoked_at IS NULL AND expires_at > $1 GROUP BY organization_id
			UNION ALL
			SELECT organization_id, 'mcp', count(*) FROM mcp_grants
			 WHERE revoked_at IS NULL AND expires_at > $1 GROUP BY organization_id`, []any{now},
			func(rows *sql.Rows) error {
				var org, kind string
				var n int
				if err := rows.Scan(&org, &kind, &n); err != nil {
					return err
				}
				if kind == "key" {
					of(org).APIKeys = n
				} else {
					of(org).AIAssistants = n
				}
				return nil
			}},
		{"monitors", `
			WITH live AS (` + live + `)
			SELECT l.organization_id,
			       count(*) FILTER (WHERE m.enabled),
			       count(*) FILTER (WHERE m.enabled AND m.last_status = 'down'),
			       min(m.tls_expires_at) FILTER (WHERE m.enabled)
			  FROM uptime_monitors m JOIN live l ON l.id = m.site_id GROUP BY l.organization_id`, nil,
			func(rows *sql.Rows) error {
				var org string
				var monitors, down int
				var cert sql.NullTime
				if err := rows.Scan(&org, &monitors, &down, &cert); err != nil {
					return err
				}
				f := of(org)
				f.UptimeMonitors, f.MonitorsDown, f.CertExpiresAt = monitors, down, nullTimePtr(cert)
				return nil
			}},
		episodeFactQuery(of),
		productFactQuery(of, now),
		// * A measurement belongs to its billing window: once the window has ended, the next window starts near zero,
		// so last window's 100% is not this one's until the checker measures it.
		{"usage", `
			SELECT organization_id, pageviews * 100 / plan_limit FROM workspace_usage
			 WHERE measured_at >= $1 AND window_end > $2`,
			[]any{now.Add(-UsageFactFreshness), now},
			func(rows *sql.Rows) error {
				var org string
				var pct int64
				if err := rows.Scan(&org, &pct); err != nil {
					return err
				}
				p := int(pct)
				of(org).UsagePct = &p
				return nil
			}},
		{"traffic", `
			SELECT organization_id, pageviews_30d, custom_events_30d FROM workspace_traffic WHERE measured_at >= $1`,
			[]any{now.Add(-TrafficFactFreshness)},
			func(rows *sql.Rows) error {
				var org string
				var pageviews, custom int64
				if err := rows.Scan(&org, &pageviews, &custom); err != nil {
					return err
				}
				f := of(org)
				f.Pageviews30d, f.CustomEvents30d = &pageviews, &custom
				return nil
			}},
		{"reach", `
			SELECT organization_id, members_unreachable FROM workspace_reach WHERE measured_at >= $1`,
			[]any{now.Add(-TrafficFactFreshness)},
			func(rows *sql.Rows) error {
				var org string
				var n int
				if err := rows.Scan(&org, &n); err != nil {
					return err
				}
				of(org).MembersUnreachable = &n
				return nil
			}},
		{"plan changes", `
			SELECT org_id, max(occurred_at) FROM org_audit_log
			 WHERE action IN ('subscription_plan_changed', 'admin_plan_granted') GROUP BY org_id`, nil,
			func(rows *sql.Rows) error {
				var org string
				var at sql.NullTime
				if err := rows.Scan(&org, &at); err != nil {
					return err
				}
				of(org).PlanChangedAt = nullTimePtr(at)
				return nil
			}},
	}
	if err := c.runSegmentFactQueries(ctx, queries); err != nil {
		return nil, err
	}
	return facts, nil
}

// ListLifecycleTimerFacts returns the facts the operator's upcoming-lifecycle-emails view dates its timers from, keyed
// by organization id: the billing (with the open offer's last day), integrations and open-episodes groups of ListSegmentFacts, from the
// very queries it runs (billingFactQuery, offerFactQuery, integrationFactQuery, episodeFactQuery), and nothing else. Every other field of the facts is
// its zero value and means nothing here.
//
// 🔴 IT IS NOT ListSegmentFacts WITH A FILTER, ON PURPOSE. The product group reads data_imports, and nothing an
// operator can reach may name that table in its SQL (Limited Use, design
// an internal note §3.9). The upcoming view is reached through
// /internal/admin, so it takes these three groups from here and never runs productFactQuery;
// TestLifecycleUpcomingReadsNameNoImportTable pins it.
func (c *Client) ListLifecycleTimerFacts(ctx context.Context, gscMaxRetries int) (map[string]*SegmentFacts, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	facts := map[string]*SegmentFacts{}
	of := segmentFactsOf(facts)
	if err := c.runSegmentFactQueries(ctx, []segmentFactQuery{
		billingFactQuery(of),
		offerFactQuery(of),
		integrationFactQuery(of, gscMaxRetries),
		episodeFactQuery(of),
	}); err != nil {
		return nil, err
	}
	return facts, nil
}

// segmentFactQuery is one read of the segment facts: its SQL, its arguments, and what to do with each row. A row's
// scan fills the facts of the workspace it names (segmentFactsOf).
type segmentFactQuery struct {
	name string
	sql  string
	args []any
	scan func(rows *sql.Rows) error
}

// segmentFactsLiveSites selects the live, non-demo sites every site-level fact counts, for the queries that join it.
const segmentFactsLiveSites = `SELECT id, organization_id, last_event_at, is_verified, is_public FROM sites
		WHERE organization_id IS NOT NULL AND deleted_at IS NULL AND NOT is_demo`

// segmentFactsOf is the accessor the scans write through: the workspace's facts in facts, created on first use.
func segmentFactsOf(facts map[string]*SegmentFacts) func(org string) *SegmentFacts {
	return func(org string) *SegmentFacts {
		f, ok := facts[org]
		if !ok {
			f = &SegmentFacts{}
			facts[org] = f
		}
		return f
	}
}

// runSegmentFactQueries runs the queries one after another, each scanning into the facts it was built over.
func (c *Client) runSegmentFactQueries(ctx context.Context, queries []segmentFactQuery) error {
	for _, q := range queries {
		rows, err := c.getDB().QueryContext(ctx, q.sql, q.args...)
		if err != nil {
			return fmt.Errorf("segment facts, %s: %w", q.name, err)
		}
		for rows.Next() {
			if err := q.scan(rows); err != nil {
				rows.Close()
				return fmt.Errorf("segment facts, %s: scan: %w", q.name, err)
			}
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return fmt.Errorf("segment facts, %s: %w", q.name, err)
		}
	}
	return nil
}

// billingFactQuery is the billing group (G2): organization_billing, one row per workspace that has one.
func billingFactQuery(of func(org string) *SegmentFacts) segmentFactQuery {
	return segmentFactQuery{"billing", `
		SELECT organization_id, subscription_status, COALESCE(billing_interval, ''), COALESCE(plan_id, ''),
		       COALESCE(billing_subscription_id, ''), grant_expires_on, cancel_at_period_end, cancel_effective_at,
		       next_charge_on, payment_failed_at, card_expires_on
		  FROM organization_billing`, nil,
		func(rows *sql.Rows) error {
			var org, status, interval, plan, sub string
			var grantEnds, nextCharge, cardExpires sql.NullTime
			var cancelAtEnd bool
			var cancelAt, failedAt sql.NullTime
			if err := rows.Scan(&org, &status, &interval, &plan, &sub, &grantEnds, &cancelAtEnd, &cancelAt, &nextCharge, &failedAt, &cardExpires); err != nil {
				return err
			}
			f := of(org)
			f.SubscriptionStatus, f.BillingInterval = status, interval
			f.Grant = plan != "" && plan != "free" && (status == "active" || status == "trialing") && sub == ""
			switch {
			case cancelAtEnd && cancelAt.Valid:
				f.PlanEndsAt = segTime(cancelAt.Time.UTC())
			case f.Grant && grantEnds.Valid:
				f.PlanEndsAt = segTime(time.Date(grantEnds.Time.Year(), grantEnds.Time.Month(), grantEnds.Time.Day()+1, 0, 0, 0, 0, time.UTC))
			}
			if nextCharge.Valid && sub != "" && status == "active" && !cancelAtEnd {
				f.RenewsOn = segTime(time.Date(nextCharge.Time.Year(), nextCharge.Time.Month(), nextCharge.Time.Day(), 0, 0, 0, 0, time.UTC))
			}
			if failedAt.Valid {
				f.PaymentFailedAt = segTime(failedAt.Time.UTC())
			}
			if cardExpires.Valid && f.RenewsOn != nil {
				if day := civilDay(cardExpires.Time); day.Before(*f.RenewsOn) {
					f.CardExpiresBeforeRenewal = segTime(day)
				}
			}
			return nil
		}}
}

// offerFactQuery is the open offer's last day to accept, for every workspace that has one (billing_offers, migration
// 286; one open offer per team). One read for all workspaces. An offer whose last day has passed is no fact: the day
// itself is still open, as billing.IsOfferExpired reads it, so the comparison is against today's UTC date.
func offerFactQuery(of func(org string) *SegmentFacts) segmentFactQuery {
	return segmentFactQuery{"offers", `
		SELECT organization_id, accept_by
		  FROM billing_offers
		 WHERE status = 'open' AND accept_by >= (now() AT TIME ZONE 'UTC')::date`, nil,
		func(rows *sql.Rows) error {
			var org string
			var acceptBy time.Time
			if err := rows.Scan(&org, &acceptBy); err != nil {
				return err
			}
			of(org).OpenOfferAcceptBy = segTime(civilDay(acceptBy))
			return nil
		}}
}

// integrationFactQuery is the integrations group (G3): Search Console, Bing and bunny.net connections on live sites.
func integrationFactQuery(of func(org string) *SegmentFacts, gscMaxRetries int) segmentFactQuery {
	return segmentFactQuery{"integrations", `
		WITH live AS (` + segmentFactsLiveSites + `)
		SELECT l.organization_id, 'gsc', count(*),
		       count(*) FILTER (WHERE g.status = 'error' AND g.retry_count >= $1),
		       max(g.last_attempt_at) FILTER (WHERE g.status = 'error' AND g.retry_count >= $1),
		       max(g.gsc_daily_backfilled_at)
		  FROM gsc_connections g JOIN live l ON l.id = g.site_id GROUP BY l.organization_id
		UNION ALL
		SELECT l.organization_id, 'bing', count(*),
		       count(*) FILTER (WHERE b.status = 'error' AND b.retry_count >= $2),
		       max(b.last_attempt_at) FILTER (WHERE b.status = 'error' AND b.retry_count >= $2),
		       max(b.first_synced_at)
		  FROM bing_connections b JOIN live l ON l.id = b.site_id GROUP BY l.organization_id
		UNION ALL
		SELECT l.organization_id, 'bunny', count(*), count(*) FILTER (WHERE n.status = 'error'),
		       NULL::timestamptz, max(n.first_synced_at)
		  FROM bunny_connections n JOIN live l ON l.id = n.site_id GROUP BY l.organization_id`,
		[]any{gscMaxRetries, BingMaxRetries},
		func(rows *sql.Rows) error {
			var org, kind string
			var n, stopped int
			var since, ready sql.NullTime
			if err := rows.Scan(&org, &kind, &n, &stopped, &since, &ready); err != nil {
				return err
			}
			f := of(org)
			switch kind {
			case "gsc":
				f.GSCConnections, f.GSCStopped, f.GSCStoppedSince, f.GSCReadyAt = n, stopped, nullTimePtr(since), nullTimePtr(ready)
			case "bing":
				f.BingConnections, f.BingStopped, f.BingStoppedSince, f.BingReadyAt = n, stopped, nullTimePtr(since), nullTimePtr(ready)
			case "bunny":
				f.BunnyConnections, f.BunnyStopped, f.BunnyReadyAt = n, stopped, nullTimePtr(ready)
			}
			return nil
		}}
}

// episodeFactQuery is the open-episodes part of the health group (G5): events rejected and install quiet.
func episodeFactQuery(of func(org string) *SegmentFacts) segmentFactQuery {
	return segmentFactQuery{"episodes", `
		WITH live AS (` + segmentFactsLiveSites + `)
		SELECT l.organization_id, 'rejected', NULL::timestamptz FROM site_rejection_episodes e JOIN live l ON l.id = e.site_id
		 WHERE e.ended_at IS NULL
		UNION ALL
		SELECT l.organization_id, 'quiet', e.started_at FROM site_install_episodes e JOIN live l ON l.id = e.site_id
		 WHERE e.ended_at IS NULL`, nil,
		func(rows *sql.Rows) error {
			var org, kind string
			var started sql.NullTime
			if err := rows.Scan(&org, &kind, &started); err != nil {
				return err
			}
			f := of(org)
			switch kind {
			case "rejected":
				f.EventsRejectedOpen = true
			case "quiet":
				f.InstallQuietOpen = true
				if started.Valid && (f.InstallQuietSince == nil || started.Time.Before(*f.InstallQuietSince)) {
					f.InstallQuietSince = segTime(started.Time.UTC())
				}
			}
			return nil
		}}
}

// productFactQuery is the product-use group (G7, G8, G9). 🔴 It is the ONLY fact query that reads data_imports, so it
// is built here and nowhere else: ListLifecycleTimerFacts, which an operator's request reaches, must never name it
// (Limited Use, design an internal note §3.9).
func productFactQuery(of func(org string) *SegmentFacts, now time.Time) segmentFactQuery {
	return segmentFactQuery{"product", `
		WITH live AS (` + segmentFactsLiveSites + `)
		SELECT l.organization_id, 'goals', count(*) FROM goals x JOIN live l ON l.id = x.site_id GROUP BY 1
		UNION ALL SELECT l.organization_id, 'funnels', count(*) FROM funnels x JOIN live l ON l.id = x.site_id GROUP BY 1
		UNION ALL SELECT l.organization_id, 'pagespeed', count(*) FROM performance_config x JOIN live l ON l.id = x.site_id
		 WHERE x.enabled GROUP BY 1
		UNION ALL SELECT l.organization_id, 'imports_done', count(*) FROM data_imports x JOIN live l ON l.id = x.site_id
		 WHERE x.status = 'completed' GROUP BY 1
		UNION ALL SELECT l.organization_id, 'imports_failed_7d', count(*) FROM data_imports x JOIN live l ON l.id = x.site_id
		 WHERE x.status = 'failed' AND x.finished_at >= $1::timestamptz - interval '7 days' GROUP BY 1
		UNION ALL SELECT organization_id, 'reports', count(*) FROM report_schedules WHERE stopped_at IS NULL GROUP BY 1
		UNION ALL SELECT organization_id, 'report_links', count(*) FROM report_snapshots
		 WHERE revoked_at IS NULL AND (expires_at IS NULL OR expires_at > $1) GROUP BY 1
		UNION ALL SELECT organization_id, 'public', count(*) FROM live WHERE is_public GROUP BY 1
		UNION ALL SELECT organization_id, 'unverified', count(*) FROM live WHERE NOT is_verified GROUP BY 1
		UNION ALL SELECT l.organization_id, 'traffic_no_goals', count(*) FROM live l
		 WHERE l.last_event_at >= $1::timestamptz - interval '30 days' AND NOT EXISTS (SELECT 1 FROM goals g WHERE g.site_id = l.id) GROUP BY 1`,
		[]any{now},
		func(rows *sql.Rows) error {
			var org, kind string
			var n int
			if err := rows.Scan(&org, &kind, &n); err != nil {
				return err
			}
			f := of(org)
			switch kind {
			case "goals":
				f.Goals = n
			case "funnels":
				f.Funnels = n
			case "pagespeed":
				f.PageSpeedSites = n
			case "imports_done":
				f.ImportsDone = n
			case "imports_failed_7d":
				f.ImportsFailed7d = n
			case "reports":
				f.ReportSchedules = n
			case "report_links":
				f.ReportLinks = n
			case "public":
				f.PublicDashboards = n
			case "unverified":
				f.SitesUnverified = n
			case "traffic_no_goals":
				f.SitesTrafficNoGoals = n
			}
			return nil
		}}
}

// segTime is a fact's instant as a pointer: absent facts are nil, never a zero time.
func segTime(t time.Time) *time.Time { return &t }
