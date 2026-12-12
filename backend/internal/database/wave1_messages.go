//go:build !community

package database

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/ciphera/pulse-backend/internal/billingstate"
)

// The lookups behind Wave 1's service emails (plan an internal note,
// "Wave 1 producers: the build"): each answers for ONE workspace with every instance a journey's message could be
// about, and internal/jobs/wave1_deliver.go decides which are due. As for the lifecycle lookups beside them,
// exactly-once is Iris's dedup index, never these. ErrNoSuchWorkspace when the workspace does not exist.

// PlanEnding is a plan that ends on a known day. Reason "canceled": the workspace cancelled at period end and EndsOn
// is the UTC day of cancel_effective_at, the day the billing pass moves it to the free plan. Reason "grant": a plan
// Ciphera granted and EndsOn is grant_expires_on, its last day.
type PlanEnding struct {
	OrganizationID string
	EndsOn         time.Time // a civil day, UTC midnight
	Reason         string
}

// Plan end reasons, the words of pulse.billing_plan_ending.v1.
const (
	PlanEndCanceled = "canceled"
	PlanEndGrant    = "grant"
)

// GetPlanEnding returns the workspace's plan end, nil when its plan does not end on a known day. A grant is
// billingstate.IsGrant: a paid plan, active or trialing, with no Mollie subscription (as in ListSegmentFacts).
func (c *Client) GetPlanEnding(ctx context.Context, orgID string) (*PlanEnding, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	if err := c.workspaceExists(ctx, orgID); err != nil {
		return nil, err
	}
	var cancelAtEnd bool
	var cancelAt, grantEnds sql.NullTime
	var plan, status, sub string
	err := c.getDB().QueryRowContext(ctx, `
		SELECT cancel_at_period_end, cancel_effective_at, COALESCE(plan_id, ''), COALESCE(subscription_status, ''),
		       COALESCE(billing_subscription_id, ''), grant_expires_on
		  FROM organization_billing WHERE organization_id = $1`, orgID).
		Scan(&cancelAtEnd, &cancelAt, &plan, &status, &sub, &grantEnds)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get plan ending: %w", err)
	}
	switch {
	case cancelAtEnd && cancelAt.Valid:
		return &PlanEnding{OrganizationID: orgID, EndsOn: civilDay(cancelAt.Time.UTC()), Reason: PlanEndCanceled}, nil
	case billingstate.IsGrant(plan, status, sub, grantEnds.Valid):
		return &PlanEnding{OrganizationID: orgID, EndsOn: civilDay(grantEnds.Time), Reason: PlanEndGrant}, nil
	}
	return nil, nil
}

// MarkGrantEndNoticed records that the "your plan ends" email for a grant ending on endsOn was produced
// (grant_end_notice_for, migration 252), which is what lets the billing pass end the grant on its own
// (EndNoticedGrants). Only for that end date: a grant re-dated since needs its own notice.
func (c *Client) MarkGrantEndNoticed(ctx context.Context, orgID string, endsOn time.Time) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	day := endsOn.Format(time.DateOnly)
	if _, err := c.getDB().ExecContext(ctx, `
		UPDATE organization_billing SET grant_end_notice_for = $2::date
		 WHERE organization_id = $1 AND grant_expires_on = $2::date`, orgID, day); err != nil {
		return fmt.Errorf("mark grant end noticed: %w", err)
	}
	return nil
}

// EndedGrant is a grant the billing pass moved to the free plan: its last day was LastDay.
type EndedGrant struct {
	OrganizationID string
	LastDay        time.Time // a civil day, UTC midnight
}

// EndNoticedGrants moves to the free plan every grant whose last day has passed (GrantExpiredSQLPredicate, the day after
// it in UTC) and whose end was announced for that very date (grant_end_notice_for = grant_expires_on): free
// entitlements, status canceled, as FinalizeCanceledSubscriptions does for a cancellation. A grant here is what the
// announcement called one (GetPlanEnding): a paid plan, active or trialing, with no Mollie subscription. A grant nobody
// was told about is untouched, so CountExpiredGrants counts it for a human. Idempotent: an ended row is no longer a grant.
func (c *Client) EndNoticedGrants(ctx context.Context, now time.Time, free FreeEntitlements) ([]EndedGrant, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	rows, err := c.getDB().QueryContext(ctx, `
		UPDATE organization_billing
		   SET subscription_status = $2, plan_id = $3, pageview_limit = $4, billing_interval = '',
		       `+planEndRetentionHoldSet+`
		       `+clearPendingChangeSet+` updated_at = NOW()
		 WHERE COALESCE(plan_id, '') NOT IN ('', 'free')
		   AND subscription_status IN ('active', 'trialing')
		   AND COALESCE(billing_subscription_id, '') = ''
		   AND grant_end_notice_for = grant_expires_on
		   AND `+GrantExpiredSQLPredicate+`
		RETURNING organization_id, grant_expires_on`, now, billingstate.StatusCanceled, free.PlanID, free.PageviewLimit)
	if err != nil {
		return nil, fmt.Errorf("end noticed grants: %w", err)
	}
	defer rows.Close()
	var out []EndedGrant
	for rows.Next() {
		var g EndedGrant
		if err := rows.Scan(&g.OrganizationID, &g.LastDay); err != nil {
			return nil, fmt.Errorf("end noticed grants: scan: %w", err)
		}
		g.LastDay = civilDay(g.LastDay)
		out = append(out, g)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("end noticed grants: %w", err)
	}
	return out, nil
}

// Renewal is a Mollie subscription that will renew on RenewsOn: active and not cancelled at period end
// (ApplyCancelAtPeriodEnd keeps next_charge_on). The Pending* fields are a plan change scheduled for that renewal,
// empty when none is.
type Renewal struct {
	OrganizationID  string
	RenewsOn        time.Time // a civil day, UTC midnight
	PlanID          string
	PageviewLimit   int64
	Interval        string
	PendingPlanID   string
	PendingLimit    int64
	PendingInterval string
	// AgreedRenewalPriceCents is the renewal price (with Belgian VAT) of the offer the subscription was created at,
	// 0 when it renews at the price list (organization_billing.agreed_offer_id, migration 286).
	AgreedRenewalPriceCents int64
}

// GetRenewal returns the workspace's next renewal, nil when nothing will renew.
func (c *Client) GetRenewal(ctx context.Context, orgID string) (*Renewal, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	if err := c.workspaceExists(ctx, orgID); err != nil {
		return nil, err
	}
	r := Renewal{OrganizationID: orgID}
	err := c.getDB().QueryRowContext(ctx, `
		SELECT next_charge_on, COALESCE(plan_id, ''), COALESCE(pageview_limit, 0), COALESCE(billing_interval, ''),
		       COALESCE(pending_plan_id, ''), COALESCE(pending_limit, 0), COALESCE(pending_interval, ''),
		       COALESCE((SELECT renewal_price_cents FROM billing_offers WHERE id = organization_billing.agreed_offer_id), 0)
		  FROM organization_billing
		 WHERE organization_id = $1
		   AND next_charge_on IS NOT NULL
		   AND COALESCE(billing_subscription_id, '') <> ''
		   AND subscription_status = 'active'
		   AND NOT cancel_at_period_end`, orgID).
		Scan(&r.RenewsOn, &r.PlanID, &r.PageviewLimit, &r.Interval, &r.PendingPlanID, &r.PendingLimit, &r.PendingInterval,
			&r.AgreedRenewalPriceCents)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get renewal: %w", err)
	}
	r.RenewsOn = civilDay(r.RenewsOn)
	return &r, nil
}

// QuietEpisode is an open silence episode (site_install_episodes) on a live site: StartedAt is the site's last event
// before the quiet, OpenedAt when a pass first saw it (the "went quiet" email's floor compares this one).
type QuietEpisode struct {
	SiteID    string
	Domain    string
	StartedAt time.Time
	OpenedAt  time.Time
}

// ListOpenQuietEpisodes returns the workspace's open silence episodes on live, non-demo sites, oldest first.
func (c *Client) ListOpenQuietEpisodes(ctx context.Context, orgID string) ([]QuietEpisode, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	if err := c.workspaceExists(ctx, orgID); err != nil {
		return nil, err
	}
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT e.site_id, COALESCE(s.domain, ''), e.started_at, e.opened_at
		  FROM site_install_episodes e
		  JOIN sites s ON s.id = e.site_id
		 WHERE s.organization_id = $1
		   AND s.deleted_at IS NULL
		   AND NOT s.is_demo
		   AND e.ended_at IS NULL
		 ORDER BY e.started_at, e.site_id`, orgID)
	if err != nil {
		return nil, fmt.Errorf("list open quiet episodes: %w", err)
	}
	defer rows.Close()
	var out []QuietEpisode
	for rows.Next() {
		var e QuietEpisode
		if err := rows.Scan(&e.SiteID, &e.Domain, &e.StartedAt, &e.OpenedAt); err != nil {
			return nil, fmt.Errorf("list open quiet episodes: scan: %w", err)
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list open quiet episodes: %w", err)
	}
	return out, nil
}

// Integration names, the words of pulse.site_integration_stopped.v1 and pulse.site_integration_ready.v1.
const (
	IntegrationSearchConsole = "search_console"
	IntegrationBing          = "bing"
	IntegrationBunny         = "bunny"
)

// StoppedIntegration is a connection on a live site that needs the user: Search Console and Bing in error at their
// retry limit, bunny.net in error (it parks only when it cannot go on). KeyRejected when its last failure was the
// provider refusing the credentials (failure_kind 'auth', migration 251). StoppedAt is when it parked: Search
// Console's and Bing's last attempt (it stops moving once they stop retrying), bunny.net's parked_at. Timezone is the
// site's, for the day the email states.
type StoppedIntegration struct {
	SiteID      string
	Domain      string
	Timezone    string
	Integration string
	KeyRejected bool
	StoppedAt   time.Time
}

// ListStoppedIntegrations returns the workspace's stopped connections on live, non-demo sites, oldest stop first.
// gscMaxRetries is the Search Console syncer's limit (gsc.MaxRetries), passed in so "stopped" has one definition, as
// in ListSegmentFacts.
func (c *Client) ListStoppedIntegrations(ctx context.Context, orgID string, gscMaxRetries int) ([]StoppedIntegration, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	if err := c.workspaceExists(ctx, orgID); err != nil {
		return nil, err
	}
	rows, err := c.getDB().QueryContext(ctx, `
		WITH live AS (
			SELECT id, COALESCE(domain, '') AS domain, COALESCE(timezone, '') AS timezone FROM sites
			 WHERE organization_id = $1 AND deleted_at IS NULL AND NOT is_demo)
		SELECT l.id, l.domain, l.timezone, 'search_console', COALESCE(g.failure_kind = 'auth', false), g.last_attempt_at
		  FROM gsc_connections g JOIN live l ON l.id = g.site_id
		 WHERE g.status = 'error' AND g.retry_count >= $2 AND g.last_attempt_at IS NOT NULL
		UNION ALL
		SELECT l.id, l.domain, l.timezone, 'bing', COALESCE(b.failure_kind = 'auth', false), b.last_attempt_at
		  FROM bing_connections b JOIN live l ON l.id = b.site_id
		 WHERE b.status = 'error' AND b.retry_count >= $3 AND b.last_attempt_at IS NOT NULL
		UNION ALL
		SELECT l.id, l.domain, l.timezone, 'bunny', COALESCE(n.failure_kind = 'auth', false), n.parked_at
		  FROM bunny_connections n JOIN live l ON l.id = n.site_id
		 WHERE n.status = 'error' AND n.parked_at IS NOT NULL
		 ORDER BY 6, 1, 4`, orgID, gscMaxRetries, BingMaxRetries)
	if err != nil {
		return nil, fmt.Errorf("list stopped integrations: %w", err)
	}
	defer rows.Close()
	var out []StoppedIntegration
	for rows.Next() {
		var si StoppedIntegration
		if err := rows.Scan(&si.SiteID, &si.Domain, &si.Timezone, &si.Integration, &si.KeyRejected, &si.StoppedAt); err != nil {
			return nil, fmt.Errorf("list stopped integrations: scan: %w", err)
		}
		out = append(out, si)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list stopped integrations: %w", err)
	}
	return out, nil
}

// ReadyIntegration is a connection on a live site whose first complete sync ended at ReadyAt: Search Console's first
// full daily backfill (gsc_daily_backfilled_at), Bing's and bunny.net's first completed sync (first_synced_at,
// migration 251). ConnectedAt is the connection's created_at: a reconnect to another property or pull zone is a new
// connection, "Connect again" to the same one keeps it (ConnectGSCConnection, ConnectBunnyConnection). From and To are
// the first and last day its daily table holds (civil days, UTC midnight), zero when it holds none.
type ReadyIntegration struct {
	SiteID      string
	Domain      string
	Integration string
	ConnectedAt time.Time
	ReadyAt     time.Time
	From, To    time.Time
}

// ListReadyIntegrations returns the workspace's connections on live, non-demo sites that became ready at or after
// since, oldest first.
func (c *Client) ListReadyIntegrations(ctx context.Context, orgID string, since time.Time) ([]ReadyIntegration, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	if err := c.workspaceExists(ctx, orgID); err != nil {
		return nil, err
	}
	rows, err := c.getDB().QueryContext(ctx, `
		WITH live AS (
			SELECT id, COALESCE(domain, '') AS domain FROM sites
			 WHERE organization_id = $1 AND deleted_at IS NULL AND NOT is_demo)
		SELECT l.id, l.domain, 'search_console', g.created_at, g.gsc_daily_backfilled_at, d.first, d.last
		  FROM gsc_connections g JOIN live l ON l.id = g.site_id
		 CROSS JOIN LATERAL (SELECT min(date) AS first, max(date) AS last FROM gsc_daily WHERE site_id = g.site_id) d
		 WHERE g.gsc_daily_backfilled_at >= $2
		UNION ALL
		SELECT l.id, l.domain, 'bing', b.created_at, b.first_synced_at, d.first, d.last
		  FROM bing_connections b JOIN live l ON l.id = b.site_id
		 CROSS JOIN LATERAL (SELECT min(date) AS first, max(date) AS last FROM bing_daily WHERE site_id = b.site_id) d
		 WHERE b.first_synced_at >= $2
		UNION ALL
		SELECT l.id, l.domain, 'bunny', n.created_at, n.first_synced_at, d.first, d.last
		  FROM bunny_connections n JOIN live l ON l.id = n.site_id
		 CROSS JOIN LATERAL (SELECT min(date) AS first, max(date) AS last FROM bunny_data WHERE site_id = n.site_id) d
		 WHERE n.first_synced_at >= $2
		 ORDER BY 5, 1, 3`, orgID, since)
	if err != nil {
		return nil, fmt.Errorf("list ready integrations: %w", err)
	}
	defer rows.Close()
	var out []ReadyIntegration
	for rows.Next() {
		var ri ReadyIntegration
		var from, to sql.NullTime
		if err := rows.Scan(&ri.SiteID, &ri.Domain, &ri.Integration, &ri.ConnectedAt, &ri.ReadyAt, &from, &to); err != nil {
			return nil, fmt.Errorf("list ready integrations: scan: %w", err)
		}
		if from.Valid && to.Valid {
			ri.From, ri.To = civilDay(from.Time), civilDay(to.Time)
		}
		out = append(out, ri)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list ready integrations: %w", err)
	}
	return out, nil
}

// PaymentFailure is a renewal payment that failed and is still unpaid: the workspace is past_due with
// payment_failed_at (ApplyPaymentFailure sets it once; a paid cure or renewal clears both, and ExpireDunning moves the
// workspace to the free plan BILLING_DUNNING_DAYS after it).
type PaymentFailure struct {
	OrganizationID string
	FailedAt       time.Time
}

// GetPaymentFailure returns the workspace's open payment failure, nil when it has none.
func (c *Client) GetPaymentFailure(ctx context.Context, orgID string) (*PaymentFailure, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	if err := c.workspaceExists(ctx, orgID); err != nil {
		return nil, err
	}
	pf := PaymentFailure{OrganizationID: orgID}
	err := c.getDB().QueryRowContext(ctx, `
		SELECT payment_failed_at FROM organization_billing
		 WHERE organization_id = $1 AND subscription_status = 'past_due' AND payment_failed_at IS NOT NULL`, orgID).
		Scan(&pf.FailedAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get payment failure: %w", err)
	}
	return &pf, nil
}
