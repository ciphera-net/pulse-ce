package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// The four lookups behind a lifecycle message Dittofeed decided is due (POST /internal/lifecycle/v1/messages;
// plan an internal note, "Message path: the build"). Dittofeed
// decides WHEN; pulse-backend re-reads the fact at that moment and decides WHETHER: internal/jobs/lifecycle_deliver.go
// applies the floor, the minimum delay and the recency to what these return. Each answers for ONE workspace.
// (Until 05-11-2026 each was one workspace's slice of an hourly job's window query; the reasoning those queries
// carried is kept below, on the rule it explains.)
//
// Exactly-once is NOT these lookups' job and must not be added to them: the guarantee is Iris's uq_events_dedup
// UNIQUE INDEX on (product, dedup_key), under the dedup keys beside the produce* functions in internal/jobs.

// ErrNoSuchWorkspace is returned when the organization does not exist.
var ErrNoSuchWorkspace = errors.New("no such workspace")

func (c *Client) workspaceExists(ctx context.Context, orgID string) error {
	var ok bool
	if err := c.getDB().QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM organizations WHERE id = $1)`, orgID).Scan(&ok); err != nil {
		return fmt.Errorf("workspace exists: %w", err)
	}
	if !ok {
		return ErrNoSuchWorkspace
	}
	return nil
}

// ListSiteLessOrgOwners returns the owners of a workspace that has no live site, newest owner first, or nothing
// when it has one. ErrNoSuchWorkspace when the workspace does not exist.
//
// 🔑 WHY THE OWNER'S joined_at (SiteLessOrg.OwnerJoinedAt) AND NOT THE ORGANISATION'S created_at. When this was
// written pulse-backend had no `organizations` table (migration 019 had dropped it). It has one again since
// migration 196 (26-09-2026, corrected 04-11-2026), but joined_at stays the anchor: it measures when this person
// got this workspace, which is what the nudge is about. Measured 09-09-2026: for an auto-provisioned workspace
// the two are 7-8 seconds apart; for one whose membership pulse mirrored later they are not (Help: org 15-07,
// member row 08-08).
//
// 🔵 "NO LIVE SITE", not "never had a site" — ruling 09-09-2026, against the recommendation in the design
// doc: an org that added a site and then deleted it DOES count. So the predicate is `deleted_at IS NULL`, and
// the 7-day soft-delete purge stops mattering because the answer is the same before and after it. ⚠️ Do not
// "fix" this to EXISTS-any-row; it is a decision.
//
// 🔑 THE DEMO SITE COUNTS AS A SITE HERE: unlike the three lookups below, this predicate has no `NOT is_demo`.
// The demo workspace holds the demo site, so it is never site-less and its team's one real member is never told
// to add one (TestDemoFenceNotifiersSiteLessOwners pins it).
//
// 🔴 A DELETED WORKSPACE IS NOT A SITE-LESS ONE, and PULSE-94 Phase 7 makes that structural rather than a
// predicate this lookup has to assert: a member row cannot outlive its team any more (migration 200's foreign
// key), and a workspace that does not exist is ErrNoSuchWorkspace. The production incident this comment used to
// describe (PULSE-58: three "add a site" emails for workspaces that no longer existed) was the self-heal writers
// re-creating a member row after deletion with a fresh joined_at — every one of those writers is deleted in
// the same phase.
func (c *Client) ListSiteLessOrgOwners(ctx context.Context, orgID string) ([]SiteLessOrg, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	if err := c.workspaceExists(ctx, orgID); err != nil {
		return nil, err
	}
	rows, err := c.getDB().QueryContext(ctx, `
		SELECT om.organization_id, om.user_id, om.joined_at
		  FROM organization_members om
		  JOIN organization_roles r
		    ON r.id = om.role_id
		   AND r.organization_id = om.organization_id
		   AND r.slug = 'owner'
		 WHERE om.organization_id = $1
		   AND NOT EXISTS (
		         SELECT 1 FROM sites s
		          WHERE s.organization_id = om.organization_id
		            AND s.deleted_at IS NULL)
		 ORDER BY om.joined_at DESC`, orgID)
	if err != nil {
		return nil, fmt.Errorf("list site-less org owners: %w", err)
	}
	defer rows.Close()
	var out []SiteLessOrg
	for rows.Next() {
		var o SiteLessOrg
		if err := rows.Scan(&o.OrganizationID, &o.OwnerUserID, &o.OwnerJoinedAt); err != nil {
			return nil, fmt.Errorf("list site-less org owners: scan: %w", err)
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// GetOrgFirstData returns the workspace's FIRST live, non-demo site to have reported data (the earliest
// first_event_at), or nil when none has. ErrNoSuchWorkspace when the workspace does not exist.
//
// 🔑 "FIRST SITE" MEANS FIRST TO RECEIVE DATA, NOT FIRST CREATED. Somebody can create three sites and install
// the script on the second one. Ordering by created_at would name the wrong site in the email; the ORDER BY is
// on first_event_at, so the workspace's earliest data is returned, whichever site produced it.
//
// 🔑 AND THAT IS ALSO WHAT STOPS A SECOND SITE RE-TRIGGERING. A workspace whose earliest data landed six months
// ago answers with a row dated six months ago, which the caller's recency check (LifecycleFirstDataConfig.
// WindowDays) refuses, even on the day it adds a brand new site. No "has this org been notified" table is needed.
//
// 🔵 LIVE SITES ONLY (deleted_at IS NULL), and this deliberately DIFFERS from the funnel report in
// an internal note, which counts soft-deleted sites on purpose. The two are not
// inconsistent: a MEASUREMENT records what happened, so deleting a site must not un-count the milestone; a
// MESSAGE has to be true at the moment it arrives, and "your first data arrived for example.com" is false if
// example.com has been deleted. When in doubt an email stays unsent, which is the direction that cannot annoy
// anybody.
//
// The demo site is never the answer, and it does not count as a workspace's first site either: it is a
// synthetic site whose generator stamps its first_event_at, so its team's one real member would be told that
// their first data had arrived on a site that never received any. (an internal note
// 20-10-2026-pulse-demo-real-app-design.md §5b, E8)
func (c *Client) GetOrgFirstData(ctx context.Context, orgID string) (*OrgFirstData, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	if err := c.workspaceExists(ctx, orgID); err != nil {
		return nil, err
	}
	var o OrgFirstData
	var domain, only sql.NullString
	err := c.getDB().QueryRowContext(ctx, `
		SELECT s.organization_id, s.id, s.domain, s.first_event_at,
		       (SELECT CASE WHEN count(*) = 1 THEN min(x.domain) END
		          FROM sites x
		         WHERE x.organization_id = s.organization_id AND x.deleted_at IS NULL AND NOT x.is_demo)
		  FROM sites s
		 WHERE s.organization_id = $1
		   AND s.deleted_at IS NULL
		   AND NOT s.is_demo
		   AND s.first_event_at IS NOT NULL
		 ORDER BY s.first_event_at ASC
		 LIMIT 1`, orgID).Scan(&o.OrganizationID, &o.SiteID, &domain, &o.FirstEventAt, &only)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get org first data: %w", err)
	}
	o.Domain = domain.String
	o.OnlySiteDomain = only.String
	return &o, nil
}

// GetInstallNeverStarted returns the site when it belongs to the workspace, is live and not a demo, and has
// NEVER stored an event, with what reached ingest from it; nil when it is not such a site (any more).
// ErrNoSuchWorkspace when the workspace does not exist.
//
// 🔑 THIS IS THE GAP, NOT A SECOND install-silent. ListStalledSites — the detector behind site_install_silent —
// requires `first_event_at IS NOT NULL`, because it measures an install going QUIET and that needs a before. A
// site that never reported at all is invisible to it by construction. This lookup is its mirror image:
// `first_event_at IS NULL` and nothing else changes.
//
// ⚠️ PER SITE, NOT PER ORG, unlike the other lifecycle lookups. A workspace can add three sites and get exactly
// one of them wrong, and the message names the one that is wrong — so the row, the payload and the dedup key
// are all site-scoped. That is correct here and would be a bug for first-data, where a per-site key would
// re-fire on every new site.
//
// 🔑 first_event_at IS NULL IS NOT "NOTHING ARRIVED" (audit D4, 04-11-2026). A site whose every event was
// quarantined, excluded by its own page rules or refused by the workspace's limit never stamps it either, and
// was told "the tracking snippet is missing from the page" while its snippet worked. So the row also carries
// what reached ingest (Verified, Dropped), and the caller decides the message from that
// (classifyInstallTraffic in internal/jobs).
//
// The demo site is never a candidate: it is a synthetic site whose generator writes its events, so a site of
// it with no first_event_at (one created some other way than by provisioning) would tell its team's one real
// member that Pulse has not heard from a site that is not meant to send anything. (an internal note
// 20-10-2026-pulse-demo-real-app-design.md §5b, E8)
func (c *Client) GetInstallNeverStarted(ctx context.Context, orgID, siteID string) (*StalledInstall, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	if err := c.workspaceExists(ctx, orgID); err != nil {
		return nil, err
	}
	var si StalledInstall
	var domain sql.NullString
	var dropped []byte
	err := c.getDB().QueryRowContext(ctx, `
		SELECT s.id, s.organization_id, s.domain, s.created_at, s.is_verified, s.site_key,
		       COALESCE((SELECT jsonb_object_agg(r.reason, r.n)
		                   FROM (SELECT d.reason, sum(d.drops) AS n
		                           FROM site_ingest_drops d
		                          WHERE d.site_id = s.id
		                          GROUP BY d.reason) r), '{}'::jsonb)
		  FROM sites s
		 WHERE s.id::text = $2
		   AND s.organization_id = $1
		   AND s.deleted_at IS NULL
		   AND NOT s.is_demo
		   AND s.first_event_at IS NULL`, orgID, siteID).Scan(&si.SiteID, &si.OrganizationID, &domain, &si.CreatedAt, &si.Verified, &si.SiteKey, &dropped)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get install never started: %w", err)
	}
	si.Domain = domain.String
	if err := json.Unmarshal(dropped, &si.Dropped); err != nil {
		return nil, fmt.Errorf("get install never started: dropped counts: %w", err)
	}
	return &si, nil
}

// GetOrgDormancy returns when the workspace last stored an event across all of its live, non-demo sites (the
// latest of their last_event_at), or nil when it never has. ErrNoSuchWorkspace when the workspace does not exist.
//
// 🔴 "HAS REPORTED AT SOME POINT" IS THE CRUEL-EMAIL GUARD. A workspace that never got data is a no_site or an
// install_stalled case, and answers nil here. Telling somebody who never finished setup that "nobody has looked
// at your workspace" describes a thing that never happened to them.
//
// 🔴 ACROSS EVERY SITE, WHICH IS WHAT MAKES THIS AN ORG-LEVEL FACT. One quiet site in an otherwise busy
// workspace is install-silent's business, not this one. Taking the MAX means a single still-reporting site keeps
// the whole workspace out of the caller's age check, which is the behaviour that lets the two detectors coexist.
//
// 🔑 AND THE AGE IS READ OFF THAT MAXIMUM. install-silent fires within 7 days per site (each site's own threshold,
// database.QuietAfterHours, since 12-11-2026; 14 days before); the caller's threshold here is 60 across the org, so
// for one silence episode the two are 53 days or more apart and cannot collide on an org-day.
// ⚠️ That separation is a CORRECTNESS CONSTRAINT, not a preference — see LifecycleDormantConfig.AfterDays.
//
// The demo site does not count: it is a synthetic site whose generator stamps its last_event_at, so once the
// generator had been stopped for 60 days its team's one real member would be told that nobody had looked at a
// workspace whose only site is not real. It is left out of the maximum, not out of the organization: a real
// site in the same organization is still judged on its own events. (an internal note
// 20-10-2026-pulse-demo-real-app-design.md §5b, E8)
func (c *Client) GetOrgDormancy(ctx context.Context, orgID string) (*DormantOrg, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	if err := c.workspaceExists(ctx, orgID); err != nil {
		return nil, err
	}
	var last sql.NullTime
	var only sql.NullString
	if err := c.getDB().QueryRowContext(ctx, `
		SELECT max(s.last_event_at), CASE WHEN count(*) = 1 THEN min(s.domain) END
		  FROM sites s
		 WHERE s.organization_id = $1
		   AND s.deleted_at IS NULL
		   AND NOT s.is_demo`, orgID).Scan(&last, &only); err != nil {
		return nil, fmt.Errorf("get org dormancy: %w", err)
	}
	if !last.Valid {
		return nil, nil
	}
	return &DormantOrg{OrganizationID: orgID, LastEventAt: last.Time, OnlySiteDomain: only.String}, nil
}

// FirstOwner is a workspace's first owner: the person who signed up and created it.
type FirstOwner struct {
	UserID   string
	JoinedAt time.Time
	// InEarlierTeam is true when this person was already a member of another workspace, joined before this one: they
	// opened another team, they did not sign up. The welcome note is for people new to Pulse, so it skips them
	// (ruled 06-12-2026). A workspace they left, or one that was deleted, no longer counts: its membership is gone.
	InEarlierTeam bool
}

// GetFirstOwner returns the workspace's earliest owner by joined_at (the person who signed up; a later owner is
// someone they promoted), or nil when it has no owner. ErrNoSuchWorkspace when the workspace does not exist. The
// welcome note is addressed to this person and timed from this instant (internal/jobs/welcome_note_deliver.go).
func (c *Client) GetFirstOwner(ctx context.Context, orgID string) (*FirstOwner, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	if err := c.workspaceExists(ctx, orgID); err != nil {
		return nil, err
	}
	var o FirstOwner
	err := c.getDB().QueryRowContext(ctx, `
		SELECT om.user_id, om.joined_at,
		       EXISTS (SELECT 1
		                 FROM organization_members other
		                WHERE other.user_id = om.user_id
		                  AND other.organization_id <> om.organization_id
		                  AND other.joined_at < om.joined_at)
		  FROM organization_members om
		  JOIN organization_roles r
		    ON r.id = om.role_id
		   AND r.organization_id = om.organization_id
		   AND r.slug = 'owner'
		 WHERE om.organization_id = $1
		 ORDER BY om.joined_at, om.user_id
		 LIMIT 1`, orgID).Scan(&o.UserID, &o.JoinedAt, &o.InEarlierTeam)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get first owner: %w", err)
	}
	return &o, nil
}
