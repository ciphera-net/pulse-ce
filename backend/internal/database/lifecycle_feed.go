package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"
)

// LifecycleFeedWorkspace is one workspace as the lifecycle feed describes it to Dittofeed: the facts the
// four lifecycle messages are judged on, read in one pass (plan an internal note,
// "Events in: the build"). Sites are live, non-demo sites, as in the first-data, install and dormancy lookups of
// lifecycle_messages.go.
//
// 🔴 NO NAME, DOMAIN, ADDRESS OR PERSON ID, by design: Dittofeed holds ids, counts and times, and Iris renders
// every name. Pending.Domain is never selected.
type LifecycleFeedWorkspace struct {
	OrganizationID string
	// OwnerJoinedAt is the earliest owner's organization_members.joined_at, the nudge's clock
	// (ListSiteLessOrgOwners says why not organizations.created_at). Nil for a workspace with no owner row.
	OwnerJoinedAt *time.Time
	// PlanID is organization_billing.plan_id; "" when the workspace has no billing row or no plan in it.
	PlanID string
	// Beta is organizations.beta_features_enabled.
	Beta bool
	// Sites counts the live, non-demo sites; SitesWithoutData those of them that never stored an event.
	Sites            int
	SitesWithoutData int
	// FirstDataAt is the earliest first_event_at (first-data's clock), LastDataAt the latest last_event_at
	// (dormant's clock). Nil while no site has stored an event.
	FirstDataAt *time.Time
	LastDataAt  *time.Time
	// Pending is the NEWEST live site that never stored an event, with what reached ingest from it, in the
	// shape the install-stalled message classifies (classifyInstallTraffic). Nil when every site has data.
	// 🔑 The newest, not the oldest (05-11-2026): an install reminder is about the site just added, and with the
	// oldest a workspace holding one abandoned site would never be reminded about a new one. Dittofeed's
	// install journey reads it when the reminder is due and sends only while it is still a site added in the
	// last 5 days, so a workspace whose new site got data and whose pending site is now an old one gets nothing.
	Pending *StalledInstall
}

// ListLifecycleFeedWorkspaces returns every workspace Pulse holds, with its lifecycle facts, ordered by id.
//
// One row per organizations row, including a workspace with no site and no owner: the feed describes every
// workspace that exists, and a workspace that no longer exists is the erasure's business
// (ListLifecycleFeedState). The drop counts are GetInstallNeverStarted's own aggregation, for the pending
// site only.
func (c *Client) ListLifecycleFeedWorkspaces(ctx context.Context) ([]LifecycleFeedWorkspace, error) {
	ctx, cancel := withTimeout(ctx, BackgroundQueryTimeout)
	defer cancel()

	rows, err := c.getDB().QueryContext(ctx, `
		WITH owners AS (
			SELECT om.organization_id, min(om.joined_at) AS joined_at
			  FROM organization_members om
			  JOIN organization_roles r
			    ON r.id = om.role_id
			   AND r.organization_id = om.organization_id
			   AND r.slug = 'owner'
			 GROUP BY om.organization_id
		), live AS (
			SELECT s.id, s.organization_id, s.created_at, s.is_verified, s.first_event_at, s.last_event_at
			  FROM sites s
			 WHERE s.organization_id IS NOT NULL
			   AND s.deleted_at IS NULL
			   AND NOT s.is_demo
		), agg AS (
			SELECT organization_id,
			       count(*)                                    AS sites,
			       count(*) FILTER (WHERE first_event_at IS NULL) AS sites_without_data,
			       min(first_event_at)                         AS first_data_at,
			       max(last_event_at)                          AS last_data_at
			  FROM live
			 GROUP BY organization_id
		), pending AS (
			SELECT DISTINCT ON (organization_id) organization_id, id, created_at, is_verified
			  FROM live
			 WHERE first_event_at IS NULL
			 ORDER BY organization_id, created_at DESC, id DESC
		)
		SELECT o.id, ow.joined_at, b.plan_id, o.beta_features_enabled,
		       COALESCE(a.sites, 0), COALESCE(a.sites_without_data, 0), a.first_data_at, a.last_data_at,
		       p.id, p.created_at, p.is_verified,
		       CASE WHEN p.id IS NULL THEN NULL ELSE
		       COALESCE((SELECT jsonb_object_agg(r.reason, r.n)
		                   FROM (SELECT d.reason, sum(d.drops) AS n
		                           FROM site_ingest_drops d
		                          WHERE d.site_id = p.id
		                          GROUP BY d.reason) r), '{}'::jsonb) END
		  FROM organizations o
		  LEFT JOIN owners ow ON ow.organization_id = o.id
		  LEFT JOIN organization_billing b ON b.organization_id = o.id
		  LEFT JOIN agg a ON a.organization_id = o.id
		  LEFT JOIN pending p ON p.organization_id = o.id
		 ORDER BY o.id`)
	if err != nil {
		return nil, fmt.Errorf("list lifecycle feed workspaces: %w", err)
	}
	defer rows.Close()

	var out []LifecycleFeedWorkspace
	for rows.Next() {
		var (
			w                   LifecycleFeedWorkspace
			joined, first, last sql.NullTime
			plan, pendingID     sql.NullString
			pendingCreated      sql.NullTime
			pendingVerified     sql.NullBool
			dropped             []byte
		)
		if err := rows.Scan(&w.OrganizationID, &joined, &plan, &w.Beta,
			&w.Sites, &w.SitesWithoutData, &first, &last,
			&pendingID, &pendingCreated, &pendingVerified, &dropped); err != nil {
			return nil, fmt.Errorf("list lifecycle feed workspaces: scan: %w", err)
		}
		w.OwnerJoinedAt = nullTimePtr(joined)
		w.FirstDataAt = nullTimePtr(first)
		w.LastDataAt = nullTimePtr(last)
		w.PlanID = plan.String
		if pendingID.Valid {
			si := &StalledInstall{
				SiteID:         pendingID.String,
				OrganizationID: w.OrganizationID,
				CreatedAt:      pendingCreated.Time,
				Verified:       pendingVerified.Bool,
			}
			if err := json.Unmarshal(dropped, &si.Dropped); err != nil {
				return nil, fmt.Errorf("list lifecycle feed workspaces: dropped counts: %w", err)
			}
			w.Pending = si
		}
		out = append(out, w)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list lifecycle feed workspaces: rows: %w", err)
	}
	return out, nil
}

func nullTimePtr(t sql.NullTime) *time.Time {
	if !t.Valid {
		return nil
	}
	v := t.Time
	return &v
}

// LifecycleFeedState is what Dittofeed was last told about one workspace (migration 248).
type LifecycleFeedState struct {
	OrganizationID string
	TraitsHash     string
	SentAt         time.Time
	// WorkspaceExists is false once the workspace is deleted: the row then drives its erasure in Dittofeed.
	WorkspaceExists bool
}

// ListLifecycleFeedState returns every row of lifecycle_feed_state, with whether its workspace still exists.
func (c *Client) ListLifecycleFeedState(ctx context.Context) ([]LifecycleFeedState, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	rows, err := c.getDB().QueryContext(ctx, `
		SELECT f.organization_id, f.traits_hash, f.sent_at,
		       EXISTS (SELECT 1 FROM organizations o WHERE o.id = f.organization_id)
		  FROM lifecycle_feed_state f
		 ORDER BY f.organization_id`)
	if err != nil {
		return nil, fmt.Errorf("list lifecycle feed state: %w", err)
	}
	defer rows.Close()

	var out []LifecycleFeedState
	for rows.Next() {
		var s LifecycleFeedState
		if err := rows.Scan(&s.OrganizationID, &s.TraitsHash, &s.SentAt, &s.WorkspaceExists); err != nil {
			return nil, fmt.Errorf("list lifecycle feed state: scan: %w", err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list lifecycle feed state: rows: %w", err)
	}
	return out, nil
}

// RecordLifecycleFeedSent stores what Dittofeed now holds for a workspace. Called only after Dittofeed
// accepted the identify, so the row never claims more than was delivered.
func (c *Client) RecordLifecycleFeedSent(ctx context.Context, orgID, traitsHash string, sentAt time.Time) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	if _, err := c.getDB().ExecContext(ctx, `
		INSERT INTO lifecycle_feed_state (organization_id, traits_hash, sent_at)
		VALUES ($1, $2, $3)
		ON CONFLICT (organization_id) DO UPDATE
		   SET traits_hash = EXCLUDED.traits_hash, sent_at = EXCLUDED.sent_at`,
		orgID, traitsHash, sentAt); err != nil {
		return fmt.Errorf("record lifecycle feed sent: %w", err)
	}
	return nil
}

// ForgetLifecycleFeedWorkspace deletes a workspace's row once Dittofeed confirmed its erasure. It refuses to
// delete the row of a workspace that exists again (a restored backup): that row still describes a live
// workspace, and deleting it would only cost a resend, but the guard keeps the erasure path from ever acting
// on a live workspace by a race.
func (c *Client) ForgetLifecycleFeedWorkspace(ctx context.Context, orgID string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	if _, err := c.getDB().ExecContext(ctx, `
		DELETE FROM lifecycle_feed_state f
		 WHERE f.organization_id = $1
		   AND NOT EXISTS (SELECT 1 FROM organizations o WHERE o.id = f.organization_id)`, orgID); err != nil {
		return fmt.Errorf("forget lifecycle feed workspace: %w", err)
	}
	return nil
}
