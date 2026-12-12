package database

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
)

// The demo site's creation (PUL-34 PR 3b, an internal note §6 step 5).
// The demo site is a synthetic site (sites.is_demo, migration 245) that only its generator writes to, and it must
// come into being in ONE statement: every shortcut through CreateSite followed by an UPDATE leaves a window in
// which a pod start does something permanent to a half-made row.

// ErrDemoSiteExists reports that the demo slot is taken: sites_one_demo_site admits one is_demo row per database,
// soft-deleted or not.
var ErrDemoSiteExists = errors.New("a demo site already exists")

// sitesOneDemoSite is the partial unique index that holds the one-demo-site rule (migration 245).
const sitesOneDemoSite = "sites_one_demo_site"

// DemoSiteSpec is everything CreateDemoSite is told about the demo site. Every other column takes the value
// CreateSite writes for an ordinary site, so that the demo's settings are the product's own defaults.
type DemoSiteSpec struct {
	UserID         string
	OrganizationID string
	Domain         string
	Name           string
	Timezone       string
	// RetentionMonths is written into data_retention_months, which since 06-11-2026 is only the mirror of the team's
	// plan for the readers outside the server (SyncSiteRetentionMirror): pass the plan's (plans.SiteRetentionMonths), so
	// pulse-daystate never reads another value for the demo site. The site's retention itself is its team's plan's, so
	// 🔴 the plan must be granted BEFORE the site exists: the retention purger runs at every pod start and records a
	// watermark at the plan's cutoff, and the rollup writer then freezes every day before it for good (GREATEST: the
	// watermark never moves back). A pod start with the site on the free tier would pin a 6-month watermark.
	RetentionMonths int
	// CreatedAt and FirstEventAt are the first generated day. first_event_at can never be corrected backwards after
	// the INSERT (TouchSitesActivity keeps the first value), and an UPDATE of created_at moves updated_at to now.
	CreatedAt    time.Time
	FirstEventAt time.Time
	// LastEventAt is a RECENT instant, never the first day's: the install-silent notifier mails every member of a
	// site whose last event is older than 14 days, and the history is written oldest first over a long backfill.
	// The generator keeps it monotonic (TouchSitesActivity takes the greater).
	LastEventAt   time.Time
	UptimeEnabled bool
}

// CreateDemoSite inserts the demo site in ONE statement and returns it as GetSiteByID reads it.
//
// It names every literal CreateSite names, with the same values, and then the columns the demo differs in:
// auto_group_dynamic_paths false (the path-cardinality job must not see a synthetic site), is_demo true (PR 3a's
// fences key on it from the first minute), is_verified true (it has no tracker to verify), is_public false (the
// public demo is served by the gate's is_demo clause, not by a share link), and the spec's retention, timestamps and
// uptime flag. It does NOT write onboarding, an audit row or a notification: those belong to provisioning, which
// decides which of them a synthetic site gets.
//
// A taken demo slot answers ErrDemoSiteExists. Every other refusal (the domain, the owner's slug) is the database's
// own unique violation, wrapped: provisioning probes for both before it calls this.
func (c *Client) CreateDemoSite(ctx context.Context, s DemoSiteSpec) (*Site, error) {
	if err := s.validate(); err != nil {
		return nil, fmt.Errorf("create demo site: %w", err)
	}

	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	id := uuid.New().String()
	slug := strings.ReplaceAll(s.Domain, ".", "-")

	// * The literals below are CreateSite's, copied, not shared: CreateSite's own comment warns that its literals
	// * drift from the schema, and TestCreateDemoSiteEqualsCreateSiteExceptWhereTheDemoDiffers compares the two rows
	// * field by field so a change to either list that the other does not follow fails there.
	query := `
		INSERT INTO sites (id, user_id, organization_id, domain, name, slug, timezone, is_public, excluded_paths,
			collect_page_paths, collect_referrers, collect_device_info, collect_geo_data, collect_screen_resolution,
			collect_audience_data,
			filter_bots, hide_unknown_locations, data_retention_months, show_referrer_domains,
			script_features,
			auto_group_dynamic_paths, uptime_enabled, is_verified, is_demo,
			first_event_at, last_event_at, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, false, $8, true, true, true, 'full', true,
			true,
			true, false, $9, false,
			'{}'::jsonb,
			false, $10, true, true,
			$11, $12, $13)
		RETURNING ` + siteColumns

	site, err := scanSiteRow(c.getDB().QueryRowContext(ctx, query,
		id, s.UserID, s.OrganizationID, s.Domain, s.Name, slug, s.Timezone, pq.Array([]string{}),
		s.RetentionMonths, s.UptimeEnabled, s.FirstEventAt, s.LastEventAt, s.CreatedAt))
	if err != nil {
		var pqErr *pq.Error
		if errors.As(err, &pqErr) && pqErr.Code == "23505" && pqErr.Constraint == sitesOneDemoSite {
			return nil, ErrDemoSiteExists
		}
		return nil, fmt.Errorf("create demo site: %w", err)
	}
	return site, nil
}

// validate refuses a spec that no demo site can be made from, before the database is asked. The INSERT would take
// most of these (empty strings are legal for it) and make a row nothing could read right.
func (s DemoSiteSpec) validate() error {
	switch {
	case s.UserID == "":
		return errors.New("the owner's user id is required")
	case s.OrganizationID == "":
		return errors.New("the team's id is required")
	case s.Domain == "":
		return errors.New("the domain is required")
	case s.Name == "":
		return errors.New("the name is required")
	case s.Timezone == "":
		return errors.New("the timezone is required (sites.timezone is never empty)")
	case s.RetentionMonths < 1:
		return fmt.Errorf("the retention must be at least 1 month, got %d (0 would keep everything forever)", s.RetentionMonths)
	case s.CreatedAt.IsZero() || s.FirstEventAt.IsZero() || s.LastEventAt.IsZero():
		return errors.New("created_at, first_event_at and last_event_at are all required")
	case s.LastEventAt.Before(s.FirstEventAt):
		return errors.New("last_event_at is before first_event_at")
	}
	return nil
}
