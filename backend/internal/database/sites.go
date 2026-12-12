package database

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ciphera/pulse-backend/internal/pagerules"
	"github.com/ciphera/pulse-backend/internal/plans"
	"github.com/google/uuid"
	"github.com/lib/pq"
	"golang.org/x/net/idna"
)

// * Site represents a user-owned site/property
type Site struct {
	ID             string  `json:"id" db:"id"`
	UserID         string  `json:"user_id" db:"user_id"`
	OrganizationID *string `json:"organization_id" db:"organization_id"`
	Domain         string  `json:"domain" db:"domain"`
	// DisplayDomain is Domain rendered for a HUMAN: an internationalised domain
	// stored as punycode ("xn--mller-kva.de") reads back as "müller.de".
	//
	// 🔴 It is a LABEL, never a value. Domain stays the only thing matched,
	// fetched, linked or copied — ingest resolves an event by Domain, and the
	// install snippet must carry what the browser sends as location.hostname.
	// Computed on scan, never stored, and fail-closed: anything ToUnicode cannot
	// decode comes back as the punycode itself.
	DisplayDomain         string          `json:"display_domain" db:"-"`
	Name                  string          `json:"name" db:"name"`
	Slug                  string          `json:"slug" db:"slug"`
	Timezone              string          `json:"timezone" db:"timezone"`
	IsPublic              bool            `json:"is_public" db:"is_public"`
	HasPassword           bool            `json:"has_password" db:"-"`
	PasswordHash          sql.NullString  `json:"-" db:"password_hash"`
	ExcludedPaths         []string        `json:"excluded_paths" db:"excluded_paths"`
	PageRules             json.RawMessage `json:"page_rules" db:"page_rules"`
	AutoGroupDynamicPaths bool            `json:"auto_group_dynamic_paths" db:"auto_group_dynamic_paths"`
	// LearnedDynamicParents is the path-cardinality job's own list (migration 202, PULSE-128):
	// parents learned to hold mostly opaque ids as children. It is job-written only — there is no
	// user-facing setter for it yet (design §3.4 waits on an owner options round) — so it is
	// serialised for the dashboard to read but never accepted on SiteUpdateParams.
	LearnedDynamicParents json.RawMessage `json:"learned_dynamic_parents" db:"learned_dynamic_parents"`
	AllowedQueryParams    []string        `json:"allowed_query_params" db:"allowed_query_params"`
	// * Data collection settings (privacy controls)
	CollectPagePaths  bool `json:"collect_page_paths" db:"collect_page_paths"`
	CollectReferrers  bool `json:"collect_referrers" db:"collect_referrers"`
	CollectDeviceInfo bool `json:"collect_device_info" db:"collect_device_info"`
	// HoneypotPrefix is a path prefix no client the tracker serves ever reports. NULL means this
	// site has no honeypot — it must never be read as "match everything", because a prefix check
	// against "" is true for every path and the verdict is instant and irreversible.
	//
	// It is `json:"-"`: it is a per-site secret whose only property is that nothing legitimate
	// reports it, so serialising it to a customer's API response would be handing it over.
	HoneypotPrefix          sql.NullString `json:"-" db:"honeypot_prefix"`
	CollectGeoData          string         `json:"collect_geo_data" db:"collect_geo_data"` // "full", "country", "none"
	CollectScreenResolution bool           `json:"collect_screen_resolution" db:"collect_screen_resolution"`
	CollectAudienceData     bool           `json:"collect_audience_data" db:"collect_audience_data"`
	// * Bot and noise filtering
	FilterBots bool `json:"filter_bots" db:"filter_bots"`
	// * Hide unknown/unresolved geographic locations from stats
	HideUnknownLocations bool `json:"hide_unknown_locations" db:"hide_unknown_locations"`
	// DataRetentionMonths is how many months of data the site keeps: its team's plan's maximum
	// (plans.SiteRetentionMonths, ruling R26), resolved from organization_billing in the same
	// statement that reads the row, never from the stored sites.data_retention_months (see
	// SyncSiteRetentionMirror for what that column still is). Always above 0.
	DataRetentionMonths int `json:"data_retention_months" db:"-"`
	// VisitorViewsEnabled gates the visitor-grain read surface (/sites/:id/visitors*).
	//
	// It is a DISPLAY gate, not a collection one — every column those endpoints read is
	// written for every site either way. Default false (migration 169, decision D2):
	// the surface is opt-in per site, and flipping it writes an org_audit_log row.
	VisitorViewsEnabled bool `json:"visitor_views_enabled" db:"visitor_views_enabled"`
	// ShowReferrerDomains renders the Referrers card's rows as the visitor's address
	// (google.com) instead of a brand name (Google) for any row whose stored referrer
	// IS a hostname (PULSE-171, decision: option A). Default false — a pure
	// DISPLAY gate like VisitorViewsEnabled above, not a collection one: nothing
	// collected or stored changes, and it writes no org_audit_log row (a presentation
	// preference, not a privacy or data-surface change).
	ShowReferrerDomains bool `json:"show_referrer_domains" db:"show_referrer_domains"`
	// IdentityWindowDays is RETIRED. It once chose how long one visitor_id lasted. No visitor_id is
	// written, whatever the value, so the stored value has no effect. The column and its CHECK
	// constraint (migration 182: -1, 0, 1, 7, 30) stay so older clients and a rollback keep working.
	//
	// Every row written before a site's switch to one-day identity has visitor_id NULL: rows
	// before 26-08-2026 never had one, and the ids written from 26-08-2026 to each site's switch
	// were nulled on 27-10-2026. Rows after a site's switch never get one. Old
	// site_identity_window_changed audit rows stay as history.
	IdentityWindowDays int `json:"identity_window_days" db:"identity_window_days"`
	// * Script feature toggles (scroll, 404, outbound, downloads, frustration, storage, ttl)
	ScriptFeatures map[string]interface{} `json:"script_features" db:"script_features"`
	// * Uptime monitoring toggle
	UptimeEnabled bool `json:"uptime_enabled" db:"uptime_enabled"`
	IsVerified    bool `json:"is_verified" db:"is_verified"`
	// * The site's platform: fingerprinted by /detect-framework, or set
	// * explicitly by the customer from the install panel's platform picker.
	// *
	// * It is deliberately NOT `omitempty`: an unset platform has to reach the
	// * client as an explicit null, because the install panel distinguishes
	// * "no platform chosen yet" (offer the picker) from "not loaded". The
	// * column was also missing from siteColumns/scanSiteRow until 09-08-2026,
	// * which made it write-only — detection persisted a value that no read
	// * path ever selected, so every client saw the field absent forever.
	DetectedFramework *string `json:"detected_framework" db:"detected_framework"`
	// * Install-health telemetry — nullable, written per event-buffer flush.
	// * NULL first_event_at => the install has never sent an event.
	FirstEventAt *time.Time `json:"first_event_at" db:"first_event_at"`
	LastEventAt  *time.Time `json:"last_event_at" db:"last_event_at"`
	CreatedAt    time.Time  `json:"created_at" db:"created_at"`
	UpdatedAt    time.Time  `json:"updated_at" db:"updated_at"`
	DeletedAt    *time.Time `json:"deleted_at,omitempty" db:"deleted_at"`
	// ImportThrough is the last day of imported history the read path shows (migration 195), NULL
	// when the site has no visible import. It is loaded with the row so the read seam's skip test
	// costs nothing: a handler holding the site knows it has no import without a query
	// (LoadImportScope). Not serialised: the import's own endpoints describe it.
	ImportThrough *time.Time `json:"-" db:"import_through"`
	// SharePages are the pages this site's public share link serves (migration 245): dashboard, pages,
	// journeys, funnels, performance, uptime, search, cdn. Default {dashboard}: an existing link serves what
	// the site's owner published until they pick more (D10). Read by the public share gate.
	SharePages []string `json:"share_pages" db:"share_pages"`
	// IsDemo marks the one public demo site (migration 245), served on the public surface at full fidelity.
	// 🔴 Synthetic data only: full fidelity on a site with real visitors publishes them one by one.
	IsDemo bool `json:"is_demo" db:"is_demo"`
	// QuietAfterHours is how many hours without an event make this site quiet (migration 269): measured from its own
	// rhythm by the install-silent notifier (QuietAfterHours, site_quiet.go), NULL until measured. Read through
	// QuietAfter. Not serialised: install_status carries what it decides.
	QuietAfterHours *int `json:"-" db:"quiet_after_hours"`
	// SiteKey is the site's second name for ingest (migration 289): 16 characters of 0-9a-f that the tracking
	// script's tag carries beside the address (data-site-key) and that stay the same when the address changes.
	// Written by the column's own DEFAULT, never by code, so no way of making a site can leave it out.
	//
	// 🔴 Not a secret, and proof of nothing: it stands in the site's own page source. Ingest admits a visit by the
	// page's address; the key only names the site when the address alone does not (api.resolveIngestSite). It goes
	// out with the site to the site's team (the dashboard builds the tag from it) and is left out of every public
	// view of a site, which are built field by field (api.NewPublicSiteView, api.NewPublicSiteResponse).
	SiteKey string `json:"site_key" db:"site_key"`
}

// Install-status enum values, derived from the event-activity timestamps.
const (
	InstallStatusNeverInstalled = "never_installed"
	InstallStatusActive         = "active"
	InstallStatusStalled        = "stalled"
)

// DeriveInstallStatus computes the install-health state from the activity
// timestamps at the given instant: InstallStatusAt over the site's own columns.
// The UI additionally renders the exact "last seen" age from last_event_at.
func (s *Site) DeriveInstallStatus(now time.Time) string {
	return InstallStatusAt(s.FirstEventAt, s.LastEventAt, s.QuietAfterHours, now)
}

// InstallStatusAt is the install-health state at now from a site's first and
// last event (sites.first_event_at, sites.last_event_at) and its measured quiet
// threshold (sites.quiet_after_hours, nil while unmeasured). It is the single
// source of truth for the enum — no status is ever stored. A site is stalled
// once it has gone longer than its own quiet threshold without an event
// (QuietAfterFor: 24 hours to 7 days, from its rhythm).
//
// Every surface that says whether a site is reporting goes through it: a whole
// Site's install_status (DeriveInstallStatus, what Warden's team page shows
// beside each site) and the operator's fleet of sites (package sitefleet, which
// reads the three columns without the rest of the row).
func InstallStatusAt(firstEventAt, lastEventAt *time.Time, quietAfterHours *int, now time.Time) string {
	if firstEventAt == nil || lastEventAt == nil {
		return InstallStatusNeverInstalled
	}
	if now.Sub(*lastEventAt) > QuietAfterFor(quietAfterHours) {
		return InstallStatusStalled
	}
	return InstallStatusActive
}

// MarshalJSON augments the serialized site with the derived install_status so
// every endpoint that returns a Site reports it consistently, computed from the
// server clock rather than populated ad hoc by each handler. The alias type
// drops Site's methods to avoid recursion.
func (s Site) MarshalJSON() ([]byte, error) {
	type alias Site
	return json.Marshal(struct {
		alias
		InstallStatus string `json:"install_status"`
	}{
		alias:         alias(s),
		InstallStatus: s.DeriveInstallStatus(time.Now()),
	})
}

// scanScriptFeatures unmarshals a JSONB []byte into the Site's ScriptFeatures map.
func scanScriptFeatures(raw []byte, site *Site) {
	if raw != nil {
		_ = json.Unmarshal(raw, &site.ScriptFeatures)
	}
	if site.ScriptFeatures == nil {
		site.ScriptFeatures = map[string]interface{}{}
	}
}

// siteColumns is the canonical column list for hydrating a complete Site row;
// it must stay in column-order lockstep with scanSiteRow. Every query that
// returns whole sites selects (or RETURNINGs) this list and scans through
// scanSiteRow — hand-copied variants of the pair are how first_event_at /
// last_event_at went missing from the role-scoped list and every site on the
// settings surface serialized as never_installed.
const siteColumns = `id, user_id, organization_id, domain, name, slug, timezone, is_public, password_hash, excluded_paths,
			page_rules, auto_group_dynamic_paths, learned_dynamic_parents, allowed_query_params,
			collect_page_paths, collect_referrers, collect_device_info, collect_geo_data, collect_screen_resolution,
			collect_audience_data,
			filter_bots, hide_unknown_locations, ` + siteRetentionPlansSQL + `, visitor_views_enabled,
			show_referrer_domains,
			identity_window_days, script_features,
			uptime_enabled, is_verified, detected_framework, honeypot_prefix, first_event_at, last_event_at, created_at, updated_at, deleted_at,
			import_through, share_pages, is_demo, quiet_after_hours, site_key`

// sitePlanIDSQL is the site's team's organization_billing.plan_id, NULL when the team has no billing
// row (or the site no team): what siteRetentionMonths resolves a retention from. It reads in the
// same statement as the row, so a failed lookup fails the read instead of defaulting to a plan. It
// is correlated on the UNALIASED table name, so a query using it names the table `sites`, as every
// siteColumns query (RETURNING included) does.
const sitePlanIDSQL = `(SELECT b.plan_id FROM organization_billing b WHERE b.organization_id = sites.organization_id)`

// siteHeldPlanSQL is the plan the site's team left less than plans.PlanEndRetentionHoldDays ago (the plan-end
// retention hold, ruling D16, stamped by planEndRetentionHoldSet), NULL when no hold is running. It reads with
// the row and is correlated the same way as sitePlanIDSQL.
const siteHeldPlanSQL = `(SELECT b.retention_hold_plan_id FROM organization_billing b
	WHERE b.organization_id = sites.organization_id AND b.retention_hold_until > NOW())`

// siteRetentionPlansSQL selects the two plan ids siteRetentionMonths resolves a retention from, in its order.
const siteRetentionPlansSQL = sitePlanIDSQL + `, ` + siteHeldPlanSQL

// siteRetentionMonths is a site's retention: its team's plan's, or while a plan-end hold runs the plan it left,
// whichever keeps longer.
func siteRetentionMonths(planID, heldPlanID sql.NullString) int {
	months := plans.SiteRetentionMonths(planID.String)
	if heldPlanID.Valid && heldPlanID.String != "" {
		if held := plans.SiteRetentionMonths(heldPlanID.String); held > months {
			months = held
		}
	}
	return months
}

// rowScanner is the subset of *sql.Row / *sql.Rows scanSiteRow needs.
type rowScanner interface {
	Scan(dest ...any) error
}

// scanSiteRow hydrates one Site from a row selected with siteColumns,
// including the derived fields (script-features map, has_password).
// displayDomainFor renders a stored (punycode) domain for a human.
//
// Fail-closed by design: ToUnicode returns an error for a malformed xn-- label,
// and on ANY doubt we show the stored ASCII rather than a guess. An ASCII domain
// round-trips unchanged, so this is a no-op for the overwhelming majority.
func displayDomainFor(domain string) string {
	if !strings.Contains(domain, "xn--") {
		return domain // fast path: nothing to decode
	}
	unicode, err := idna.ToUnicode(domain)
	if err != nil || unicode == "" || unicode == domain {
		return domain
	}
	// 🔴 ROUND-TRIP ASSERT, and it is not belt-and-braces. ToUnicode's error is
	// not sufficient on its own: "xn--.de" decodes to ".de" with a NIL error,
	// and "xn--u-ccb.com" decodes to a DECOMPOSED "ü.com" that re-encodes to a
	// different punycode. Either would put a label on screen that is not this
	// domain. Only a label that re-encodes to exactly what we stored is this
	// domain's label; anything else falls back to the stored ASCII.
	if back, err := idna.Lookup.ToASCII(unicode); err != nil || back != domain {
		return domain
	}
	return unicode
}

func scanSiteRow(row rowScanner) (*Site, error) {
	var site Site
	var scriptFeaturesJSON []byte
	var planID, heldPlanID sql.NullString
	if err := row.Scan(
		&site.ID,
		&site.UserID,
		&site.OrganizationID,
		&site.Domain,
		&site.Name,
		&site.Slug,
		&site.Timezone,
		&site.IsPublic,
		&site.PasswordHash,
		pq.Array(&site.ExcludedPaths),
		&site.PageRules,
		&site.AutoGroupDynamicPaths,
		&site.LearnedDynamicParents,
		pq.Array(&site.AllowedQueryParams),
		&site.CollectPagePaths,
		&site.CollectReferrers,
		&site.CollectDeviceInfo,
		&site.CollectGeoData,
		&site.CollectScreenResolution,
		&site.CollectAudienceData,
		&site.FilterBots,
		&site.HideUnknownLocations,
		&planID,
		&heldPlanID,
		&site.VisitorViewsEnabled,
		&site.ShowReferrerDomains,
		&site.IdentityWindowDays,
		&scriptFeaturesJSON,
		&site.UptimeEnabled,
		&site.IsVerified,
		&site.DetectedFramework,
		&site.HoneypotPrefix,
		&site.FirstEventAt,
		&site.LastEventAt,
		&site.CreatedAt,
		&site.UpdatedAt,
		&site.DeletedAt,
		&site.ImportThrough,
		pq.Array(&site.SharePages),
		&site.IsDemo,
		&site.QuietAfterHours,
		&site.SiteKey,
	); err != nil {
		return nil, err
	}
	scanScriptFeatures(scriptFeaturesJSON, &site)
	site.HasPassword = site.PasswordHash.Valid && site.PasswordHash.String != ""
	site.DisplayDomain = displayDomainFor(site.Domain)
	site.DataRetentionMonths = siteRetentionMonths(planID, heldPlanID)
	return &site, nil
}

// * CreateSite creates a new site
func (c *Client) CreateSite(ctx context.Context, userID string, organizationID *string, domain, name, timezone string) (*Site, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	id := uuid.New().String()
	if timezone == "" {
		timezone = "UTC"
	}

	// 🔴 EVERY COLLECTION SETTING BELOW IS A LITERAL, NOT THE COLUMN'S DEFAULT.
	//
	// This INSERT names collect_geo_data, the four booleans, data_retention_months
	// and (since PULSE-171) show_referrer_domains explicitly, so it never falls
	// through to the schema.
	// Changing a migration's DEFAULT therefore does NOTHING for a new site on its own
	// — which is the trap migration 181 was written around: it moves the default to
	// 'full' (decision 10-09-2026, reversing the deliberate 'country' of
	// migrations 070 and 088) and this literal moves with it, in the same commit.
	// Change one and the schema and the code disagree about what a new customer's
	// privacy setting is, silently, in the code's favour. show_referrer_domains
	// happens to agree with its column DEFAULT today (false), but it is written as a
	// literal anyway, for the same reason as every other setting in this list: so a
	// future default change is forced to touch this line too, rather than silently
	// diverging from it.
	// data_retention_months is not a setting since 06-11-2026: its 6 is only the plan
	// mirror's first value until the next sync (SyncSiteRetentionMirror); the site keeps
	// its team's plan's retention from its first read (Site.DataRetentionMonths).
	query := `
		INSERT INTO sites (id, user_id, organization_id, domain, name, slug, timezone, is_public, excluded_paths,
			collect_page_paths, collect_referrers, collect_device_info, collect_geo_data, collect_screen_resolution,
			collect_audience_data,
			filter_bots, hide_unknown_locations, data_retention_months, show_referrer_domains,
			script_features)
		VALUES ($1, $2, $3, $4, $5, $8, $7, false, $6, true, true, true, 'full', true,
			true,
			true, false, 6, false, '{}'::jsonb)
		RETURNING ` + siteColumns

	insert := func(slug string) (*Site, error) {
		return scanSiteRow(c.getDB().QueryRowContext(ctx, query, id, userID, organizationID, domain, name, pq.Array([]string{}), timezone, slug))
	}
	// * The slug is unique per person (idx_sites_user_slug, migration 109), a site in the bin included, and two
	// * addresses can make one plain slug (a.b-c.com and a-b.c.com both make a-b-c-com). The second one takes the slug
	// * of its own the address change uses (siteAddressSlugOfItsOwn, which ends in the site's id), so a taken slug never
	// * refuses an address that is free. A refused INSERT wrote nothing, so the second try is the whole of it. Nothing
	// * routes by the slug.
	site, err := insert(SiteAddressSlug(domain))
	if violatesUnique(err, sitesUserSlugUnique) {
		site, err = insert(siteAddressSlugOfItsOwn(domain, id))
	}
	if err != nil {
		return nil, fmt.Errorf("create site: %w", err)
	}

	return site, nil
}

// * GetSiteByID retrieves a site by ID
func (c *Client) GetSiteByID(ctx context.Context, siteID string) (*Site, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `SELECT ` + siteColumns + ` FROM sites WHERE id = $1`

	site, err := scanSiteRow(c.getDB().QueryRowContext(ctx, query, siteID))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("get site by id: %w", err)
	}

	return site, nil
}

// * GetSiteByDomain retrieves a site by domain
func (c *Client) GetSiteByDomain(ctx context.Context, domain string) (*Site, error) {
	ctx, cancel := withTimeout(ctx, IngestQueryTimeout)
	defer cancel()

	query := `SELECT ` + siteColumns + ` FROM sites WHERE domain = $1 AND deleted_at IS NULL`

	site, err := scanSiteRow(c.getDB().QueryRowContext(ctx, query, domain))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("get site by domain: %w", err)
	}

	return site, nil
}

// * GetDemoSite retrieves THE demo site (sites.is_demo, migration 245), or (nil, nil) when there is none or it
// * has been soft-deleted. At most one row per database can be is_demo (the partial unique index
// * sites_one_demo_site), so the lookup is never ambiguous. The row is scanned exactly as GetSiteByID scans it.
// *
// * 🔑 A soft-deleted demo site is NOT returned here, like every other lookup of a live site. A caller that must
// * know of one anyway (a provisioning command refusing to create a second beside it) cannot use this: IsDemoSite
// * and OrgHoldsDemoSite count a soft-deleted row, and this does not.
func (c *Client) GetDemoSite(ctx context.Context) (*Site, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `SELECT ` + siteColumns + ` FROM sites WHERE is_demo AND deleted_at IS NULL`

	site, err := scanSiteRow(c.getDB().QueryRowContext(ctx, query))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("get demo site: %w", err)
	}

	return site, nil
}

// * ListSitesByUserID retrieves all sites for a user
func (c *Client) ListSitesByUserID(ctx context.Context, userID string) ([]*Site, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `
		SELECT ` + siteColumns + `
		FROM sites
		WHERE user_id = $1 AND deleted_at IS NULL
		ORDER BY created_at DESC
	`

	rows, err := c.getDB().QueryContext(ctx, query, userID)
	if err != nil {
		return nil, fmt.Errorf("list sites by user id: %w", err)
	}
	defer rows.Close()

	var sites []*Site
	for rows.Next() {
		site, err := scanSiteRow(rows)
		if err != nil {
			return nil, fmt.Errorf("list sites by user id: scan: %w", err)
		}
		sites = append(sites, site)
	}

	return sites, rows.Err()
}

// * ListSitesByOrganizationID retrieves all sites for an organization
func (c *Client) ListSitesByOrganizationID(ctx context.Context, organizationID string) ([]*Site, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `
		SELECT ` + siteColumns + `
		FROM sites
		WHERE organization_id = $1 AND deleted_at IS NULL
		ORDER BY created_at DESC
	`

	rows, err := c.getDB().QueryContext(ctx, query, organizationID)
	if err != nil {
		return nil, fmt.Errorf("list sites by organization id: %w", err)
	}
	defer rows.Close()

	var sites []*Site
	for rows.Next() {
		site, err := scanSiteRow(rows)
		if err != nil {
			return nil, fmt.Errorf("list sites by organization id: scan: %w", err)
		}
		sites = append(sites, site)
	}

	return sites, rows.Err()
}

// ListSitesWithAutoGroupDynamicPaths returns every non-deleted site with auto_group_dynamic_paths
// on — the path-cardinality job's (internal/pathcardinality) candidate population. Learning and
// applying a learned parent are both gated on this same flag (design §3.1: "per site with
// auto_group_dynamic_paths on"), so a site that has it off is invisible to the job entirely,
// never merely skipped after being loaded.
func (c *Client) ListSitesWithAutoGroupDynamicPaths(ctx context.Context) ([]*Site, error) {
	ctx, cancel := withTimeout(ctx, SlowQueryTimeout)
	defer cancel()

	query := `
		SELECT ` + siteColumns + `
		FROM sites
		WHERE auto_group_dynamic_paths = true AND deleted_at IS NULL
		ORDER BY id
	`
	rows, err := c.getDB().QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("list sites with auto group dynamic paths: %w", err)
	}
	defer rows.Close()

	var sites []*Site
	for rows.Next() {
		site, err := scanSiteRow(rows)
		if err != nil {
			return nil, fmt.Errorf("list sites with auto group dynamic paths: scan: %w", err)
		}
		sites = append(sites, site)
	}
	return sites, rows.Err()
}

// * CountSitesByOrganizationID returns the number of sites for an organization (for billing usage).
func (c *Client) CountSitesByOrganizationID(ctx context.Context, organizationID string) (int, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `SELECT COUNT(*) FROM sites WHERE organization_id = $1`
	var count int
	err := c.getDB().QueryRowContext(ctx, query, organizationID).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("count sites by organization id: %w", err)
	}

	return count, nil
}

// * SiteUpdateParams contains all updateable site fields
type SiteUpdateParams struct {
	Name                    string
	Timezone                string
	IsPublic                bool
	PasswordHash            sql.NullString
	ExcludedPaths           []string
	PageRules               json.RawMessage
	AutoGroupDynamicPaths   bool
	CollectPagePaths        bool
	CollectReferrers        bool
	CollectDeviceInfo       bool
	CollectGeoData          string
	CollectScreenResolution bool
	CollectAudienceData     bool
	// Bot and noise filtering
	FilterBots bool
	// Hide unknown/unresolved geographic locations from stats
	HideUnknownLocations bool
	// (No retention: a site keeps its team's plan's, which no update writes. Site.DataRetentionMonths.)
	// Visitor-grain read surface gate (display gate, not a collection one)
	VisitorViewsEnabled bool
	// ShowReferrerDomains: render the Referrers card's host-like rows as the address
	// instead of a brand name (PULSE-171). Display-only; default false.
	ShowReferrerDomains bool
	// IdentityWindowDays: -1 session only, 0 calendar month (default), else 1/7/30.
	// A CHECK constraint pins the domain, so an out-of-range value fails the
	// UPDATE rather than silently storing a window nothing implements.
	IdentityWindowDays int
	// Script feature toggles
	ScriptFeatures map[string]interface{}
	// Uptime monitoring toggle
	UptimeEnabled bool
	// Allowed query params to keep in page paths
	AllowedQueryParams []string
}

// * UpdateSite updates a site
func (c *Client) UpdateSite(ctx context.Context, siteID string, params SiteUpdateParams) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	sf := params.ScriptFeatures
	if sf == nil {
		sf = map[string]interface{}{}
	}
	scriptFeaturesJSON, err := json.Marshal(sf)
	if err != nil {
		return fmt.Errorf("update site: marshal script_features: %w", err)
	}

	// Defense-in-depth (11-04-2026): coerce empty/nil PageRules to the empty
	// JSON array. The handler is supposed to have filled this from the
	// existing site row if the request omitted the field, but if any caller
	// (current or future) passes empty bytes through here, lib/pq will
	// forward that as an empty string to Postgres's jsonb column, which
	// fails with "invalid input syntax for type json". Emitting "[]" keeps
	// the UPDATE valid and preserves the "no rules" semantic.
	pageRulesJSON := params.PageRules
	if len(pageRulesJSON) == 0 {
		pageRulesJSON = json.RawMessage("[]")
	}

	query := `
		UPDATE sites
		SET name = $1, timezone = $2, is_public = $3, password_hash = $4, excluded_paths = $5,
			collect_page_paths = $6, collect_referrers = $7, collect_device_info = $8,
			collect_geo_data = $9, collect_screen_resolution = $10, collect_audience_data = $11,
			filter_bots = $12, hide_unknown_locations = $13,
			script_features = $14,
			uptime_enabled = $15,
			page_rules = $16, auto_group_dynamic_paths = $17,
			allowed_query_params = $18,
			visitor_views_enabled = $19,
			identity_window_days = $20,
			show_referrer_domains = $21
		WHERE id = $22 AND deleted_at IS NULL
	`

	result, err := c.getDB().ExecContext(ctx, query,
		params.Name, params.Timezone, params.IsPublic, params.PasswordHash, pq.Array(params.ExcludedPaths),
		params.CollectPagePaths, params.CollectReferrers, params.CollectDeviceInfo,
		params.CollectGeoData, params.CollectScreenResolution, params.CollectAudienceData,
		params.FilterBots, params.HideUnknownLocations,
		scriptFeaturesJSON,
		params.UptimeEnabled,
		pageRulesJSON, params.AutoGroupDynamicPaths,
		pq.Array(params.AllowedQueryParams),
		params.VisitorViewsEnabled,
		params.IdentityWindowDays,
		params.ShowReferrerDomains,
		siteID,
	)
	if err != nil {
		return fmt.Errorf("update site: %w", err)
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("update site: rows affected: %w", err)
	}

	if rowsAffected == 0 {
		return errors.New("site not found")
	}

	return nil
}

// * ResetModule represents a data module that can be selectively reset
type ResetModule string

const (
	ResetModuleAnalytics     ResetModule = "analytics"
	ResetModuleJourneys      ResetModule = "journeys"
	ResetModuleFunnels       ResetModule = "funnels"
	ResetModuleUptime        ResetModule = "uptime"
	ResetModulePerformance   ResetModule = "pagespeed"
	ResetModuleCDN           ResetModule = "cdn"
	ResetModuleSearchConsole ResetModule = "search_console"
	ResetModuleBing          ResetModule = "bing"
)

// * AllResetModules is the complete set of valid reset modules
var AllResetModules = []ResetModule{
	ResetModuleAnalytics,
	ResetModuleJourneys,
	ResetModuleFunnels,
	ResetModuleUptime,
	ResetModulePerformance,
	ResetModuleCDN,
	ResetModuleSearchConsole,
	ResetModuleBing,
}

// * ValidateResetModules checks that all provided modules are valid and returns
// * an error listing any unrecognised names
func ValidateResetModules(modules []string) ([]ResetModule, error) {
	valid := make(map[ResetModule]bool, len(AllResetModules))
	for _, m := range AllResetModules {
		valid[m] = true
	}

	var parsed []ResetModule
	var invalid []string
	seen := make(map[ResetModule]bool)
	for _, raw := range modules {
		m := ResetModule(strings.TrimSpace(raw))
		if !valid[m] {
			invalid = append(invalid, raw)
			continue
		}
		if !seen[m] {
			parsed = append(parsed, m)
			seen[m] = true
		}
	}
	if len(invalid) > 0 {
		return nil, fmt.Errorf("invalid modules: %s", strings.Join(invalid, ", "))
	}
	if len(parsed) == 0 {
		return nil, fmt.Errorf("at least one module is required")
	}
	return parsed, nil
}

// * analyticsDerivedTables is every per-site table whose rows are computed from the site's
// * events. An analytics reset deletes the site's rows from each of them in the same transaction
// * as the events themselves (PULSE-321, pulse-backend#1044). Until 06-10-2026 the reset deleted
// * only `events` and the frozen `daily_stats`, so every rollup added since survived it — and
// * because `rollup_state` survived too, the confirmed-day gate (rollup_confirmed.go) kept
// * serving the pre-reset days from those rollups.
// *
// * 🔴 The two STATE tables are on this list on purpose, the `journey_day_state` lesson below:
// * with no `rollup_state` row a past day is unconfirmed and is computed live from the (now empty)
// * events, and with no `legacy_aggregator_state` row the legacy cycle sees the day as never
// * written. Neither starts a history backfill: the rollup writer's due list is only today,
// * yesterday and the day before plus dirty rows (rollup_writer.go buildDueList), and the legacy
// * cycle's is the same three days (aggregator.go recomputeDays) plus conviction self-heal spans.
// *
// * A new site-keyed table derived from events belongs here.
// * TestEverySiteKeyedTableIsClassifiedForReset fails until it is placed on this list or given a
// * reason to survive the reset.
var analyticsDerivedTables = []string{
	"rollup_state",
	"legacy_aggregator_state",
	// * The ingest drift check's accepted-events counts (migration 237): it compares each closed
	// * day's count with the rows ClickHouse holds, so a count that outlived the events it counted
	// * would read as a loss (PulseIngestDriftLoss) for every day the reset erased.
	"ingest_accepted_daily",
	// * Barry's conversations about the site (migration 267, PUL-78): every answer quotes the site's
	// * figures and its steps keep what the tools read, so a history that outlived the reset would show
	// * numbers the dashboard no longer has, and would keep a copy of data the reset was asked to erase.
	// * The monthly allowance is counted in barry_usage, so deleting turns refunds no questions.
	"barry_turns",
	// * Analyst's weekly watcher (migration 272): each verdict quotes the site's visitors and usual level, and each
	// * episode was opened from them, so both go with the figures they were judged from. The reset is itself a site
	// * hold, so the watcher judges none of the site's weeks until four whole weeks follow it.
	"analyst_watch_verdicts",
	"analyst_watch_episodes",
	// * Analyst's explanations of those episodes (migration 273) quote the same figures and the lookups behind them.
	// * Deleting the episodes cascades to them; listed so the reset test seeds and checks them too.
	"analyst_watch_findings",
	// * The best-day and visitor-milestone emails' ledger (migration 283): the record day and its visitors, the days
	// * with visits, the visitors so far and the first day of the site's own tracking, each counted from the events the
	// * reset deletes, and the emails quote them ("since Pulse started counting on"). Without its row the site's next
	// * pass is a first pass over what the dashboard still has; a mark passed again meets its dedup key at Iris, which
	// * answers duplicate and sends nothing, so no mark is ever emailed twice.
	"site_moments",
}

// * AnalyticsResetTables returns a copy of analyticsDerivedTables, for the reset tests.
func AnalyticsResetTables() []string {
	return append([]string(nil), analyticsDerivedTables...)
}

// * ResetSiteData selectively deletes collected data for the requested modules.
// * All deletes run inside a single transaction so either everything succeeds or
// * nothing is changed.
// *
// * Resetting analytics also CANCELS the site's import (PULSE-83, design §3.2): imported
// * history is analytics, and a reset that left it on the dashboard would not be one. It
// * returns the import it cancelled, nil when there was none, so the caller can audit it.
func (c *Client) ResetSiteData(ctx context.Context, siteID string, modules []ResetModule) (*CancelledDataImport, error) {
	return c.resetSiteData(ctx, siteID, modules, nil)
}

// * ResetSiteDataOnClickHouse is ResetSiteData once ClickHouse is the system of record for events
// * (INGEST_TARGET=clickhouse; Phase 4 cut gate 2, an internal note
// * §4A.13). The same transaction, statement for statement, with one difference in the analytics
// * module: Postgres `events` is not touched (it receives nothing after the cut, and its frozen
// * pre-cut copy is dropped with the table, as retention leaves it), and the convicted-session holds
// * are not deleted here. In their place the transaction writes the site's reset record
// * (event_deletions, reason 'site_reset', migration 241) with versionThrough, which
// * internal/sitereset deletes against after the commit, holds included. Only internal/sitereset
// * calls it, holding the site's events lock.
func (c *Client) ResetSiteDataOnClickHouse(ctx context.Context, siteID string, modules []ResetModule, versionThrough uint64) (*CancelledDataImport, SiteResetRecord, error) {
	rec := &siteResetRecording{versionThrough: versionThrough}
	cancelled, err := c.resetSiteData(ctx, siteID, modules, rec)
	return cancelled, rec.record, err
}

// * siteResetRecording carries ResetSiteDataOnClickHouse's bound into the transaction and its
// * record back out.
type siteResetRecording struct {
	versionThrough uint64
	record         SiteResetRecord
}

// * resetSiteData is ResetSiteData's transaction. recording is nil while Postgres `events` is the
// * system of record (today's reset, unchanged) and set once ClickHouse is.
func (c *Client) resetSiteData(ctx context.Context, siteID string, modules []ResetModule, recording *siteResetRecording) (*CancelledDataImport, error) {
	ctx, cancel := withTimeout(ctx, SlowQueryTimeout)
	defer cancel()

	tx, err := c.getDB().BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("reset site data: begin tx: %w", err)
	}
	defer tx.Rollback()
	var cancelled *CancelledDataImport

	moduleSet := make(map[ResetModule]bool, len(modules))
	for _, m := range modules {
		moduleSet[m] = true
	}

	// * Analytics: events and every table derived from them (analyticsDerivedTables)
	if moduleSet[ResetModuleAnalytics] && recording != nil {
		// * ClickHouse is the system of record: the record, never a Postgres DELETE (one path per
		// * mode). The holds stay until internal/sitereset has deleted the events they hide.
		rec, err := recordSiteResetTx(ctx, tx, siteID, recording.versionThrough)
		if err != nil {
			return nil, fmt.Errorf("reset analytics: %w", err)
		}
		recording.record = rec
	}
	if moduleSet[ResetModuleAnalytics] && recording == nil {
		// * After the ingest cut the analytics reset is internal/sitereset's ClickHouse reset (it
		// * passes the recording); a Postgres reset then would empty a frozen table and leave every
		// * event in the system of record. Refused (Phase 4 §4A.15).
		if PostgresEventsRetired() {
			return nil, fmt.Errorf("reset analytics: %w", ErrPostgresEventsRetired)
		}
		// * 🔴 The marker and the statement are on SEPARATE lines. From 10-08-2026 they shared one
		// * line, which made the whole statement part of the SQL comment: every analytics reset
		// * returned 500 and deleted nothing. TestNoSQLStatementIsSwallowedByAComment pins the shape.
		if _, err := tx.ExecContext(ctx, `
		-- cerberus-visibility-exempt: DELETER. It removes rows rather than counting them.
		DELETE FROM events WHERE site_id = $1`, siteID); err != nil {
			return nil, fmt.Errorf("reset analytics: delete events: %w", err)
		}
		// * The site's rows in the previous filter's holds table go with its events, in the same
		// * transaction (previous_filter_tables.go). Nothing writes that table any more; it leaves
		// * with the previous filter's tables.
		if err := c.deleteSiteHolds(ctx, tx, siteID); err != nil {
			return nil, fmt.Errorf("reset analytics: %w", err)
		}
	}
	if moduleSet[ResetModuleAnalytics] {
		// * The table names come from the constant list above, never from the request.
		for _, table := range analyticsDerivedTables {
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE site_id = $1`, siteID); err != nil {
				return nil, fmt.Errorf("reset analytics: delete %s: %w", table, err)
			}
		}
		// * Imported history, in this same transaction: the import goes cancelled, its
		// * credential forgotten (and queued for revocation) and import_through cleared, so
		// * the imported days leave every surface at the same instant the native ones do.
		// * The worker then deletes the imported rows in batches (DeleteCancelledDataImportRows),
		// * which never holds one long lock inside this transaction.
		cancelled, err = cancelDataImportTx(ctx, tx, `di.site_id = $1 AND di.status <> 'cancelled'`, siteID, "")
		if errors.Is(err, ErrDataImportStale) {
			cancelled, err = nil, nil
		}
		if err != nil {
			return nil, fmt.Errorf("reset analytics: %w", err)
		}
	}

	// * Journeys: journey_day_state. The rows themselves live on ClickHouse only (session_flows and
	// * path_transitions were retired, PUL-17): the caller tombstones them there first, under the
	// * site's Journeys lock (internal/api resetSiteDataLocked), and this clears the completion record.
	if moduleSet[ResetModuleJourneys] {
		// * 🔴 journey_day_state (PULSE-284, pulse-backend#992) is the forward aggregator's ONLY
		// * resume signal (database.GetLastCompletedFlowDate) — leaving its rows behind here would
		// * make a reset permanent: buildJobsForSite would believe the site is already caught up
		// * through the pre-reset watermark and never rebuild a single day of the history the reset
		// * just tombstoned.
		if _, err := tx.ExecContext(ctx, `DELETE FROM journey_day_state WHERE site_id = $1`, siteID); err != nil {
			return nil, fmt.Errorf("reset journeys: delete journey_day_state: %w", err)
		}
	}

	// * Funnels: funnels, goals
	if moduleSet[ResetModuleFunnels] {
		if _, err := tx.ExecContext(ctx, `DELETE FROM funnels WHERE site_id = $1`, siteID); err != nil {
			return nil, fmt.Errorf("reset funnels: delete funnels: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM goals WHERE site_id = $1`, siteID); err != nil {
			return nil, fmt.Errorf("reset funnels: delete goals: %w", err)
		}
	}

	// * Uptime: uptime_checks, uptime_daily_stats, uptime_incidents (keeps
	// * monitors as they are config). Incidents matter most here — they are
	// * the durable record that outlives the 90-day raw retention, so a
	// * "reset" that left them behind would not be one.
	if moduleSet[ResetModuleUptime] {
		if _, err := tx.ExecContext(ctx, `DELETE FROM uptime_checks WHERE monitor_id IN (SELECT id FROM uptime_monitors WHERE site_id = $1)`, siteID); err != nil {
			return nil, fmt.Errorf("reset uptime: delete uptime_checks: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM uptime_daily_stats WHERE monitor_id IN (SELECT id FROM uptime_monitors WHERE site_id = $1)`, siteID); err != nil {
			return nil, fmt.Errorf("reset uptime: delete uptime_daily_stats: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM uptime_incidents WHERE monitor_id IN (SELECT id FROM uptime_monitors WHERE site_id = $1)`, siteID); err != nil {
			return nil, fmt.Errorf("reset uptime: delete uptime_incidents: %w", err)
		}
	}

	// * Performance: performance_checks (keeps config)
	if moduleSet[ResetModulePerformance] {
		if _, err := tx.ExecContext(ctx, `DELETE FROM performance_checks WHERE site_id = $1`, siteID); err != nil {
			return nil, fmt.Errorf("reset pagespeed: delete performance_checks: %w", err)
		}
	}

	// * CDN: bunny_data rows (keeps the connection).
	// * The reset also REQUESTS A FULL RE-SYNC — without it the next pass
	// * would heal only the trailing 7 days and the wiped history would
	// * never come back.
	if moduleSet[ResetModuleCDN] {
		if _, err := tx.ExecContext(ctx, `DELETE FROM bunny_data WHERE site_id = $1`, siteID); err != nil {
			return nil, fmt.Errorf("reset cdn: delete bunny_data: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE bunny_connections SET full_sync_requested_at = NOW() WHERE site_id = $1`, siteID); err != nil {
			return nil, fmt.Errorf("reset cdn: request full re-sync: %w", err)
		}
	}

	// * Search Console: every stored copy of the site's Google data — gsc_data (query x page),
	// * gsc_countries, gsc_devices and gsc_daily (the site-level totals) — keeping the connection.
	// * Google stays the source of truth and Pulse holds a copy, so a reset erases the copy and
	// * pulls it again, the same meaning the CDN reset above has (PULSE-324, pulse-backend#1045).
	// * Until 06-10-2026 only gsc_data was deleted: the daily totals, countries and devices kept
	// * their whole history and the query table restarted a week before the reset.
	// *
	// * The reset also REQUESTS A FULL RE-SYNC. An ordinary pass re-fetches only a trailing 7 days
	// * (gsc/syncer.go syncConnection), so without it the erased history would never come back
	// * past the last week.
	// *
	// * 🔴 And it CLEARS gsc_daily_backfilled_at. The read gate (gscDailySourceReady) checks that
	// * column and nothing else, so a stamped watermark over an emptied gsc_daily would serve zeros
	// * as Google's own totals, and nothing re-backfills past days once the watermark is stamped.
	// * With it cleared, the page reads the legacy aggregation over the (now empty) gsc_data until
	// * the next pass re-runs the zero-error-gated daily backfill and stamps it again. A pass that
	// * was already running when this commits cannot stamp it early: SetGSCDailyBackfilled stamps
	// * only while the full-sync request it served is still the one on the row.
	// *
	// * ⚠️ The requested full sync clears its flag even when some query/country/device rows fail to
	// * upsert (UpdateGSCConnectionSynced); only the daily totals carry a zero-error gate of their
	// * own. A breakdown row that fails further back than 7 days stays missing until the next full
	// * sync. Accepted: gsc_daily, which the KPI band and the daily chart read, is never served
	// * partial.
	if moduleSet[ResetModuleSearchConsole] {
		// * One literal statement per table, not a "DELETE FROM " + name loop: a dynamic-table
		// * template is what the presence-writers tripwire (aggregator/presence_writers_test.go)
		// * has to allowlist, and these tables have nothing to do with it.
		if _, err := tx.ExecContext(ctx, `DELETE FROM gsc_data WHERE site_id = $1`, siteID); err != nil {
			return nil, fmt.Errorf("reset search_console: delete gsc_data: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM gsc_countries WHERE site_id = $1`, siteID); err != nil {
			return nil, fmt.Errorf("reset search_console: delete gsc_countries: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM gsc_devices WHERE site_id = $1`, siteID); err != nil {
			return nil, fmt.Errorf("reset search_console: delete gsc_devices: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM gsc_daily WHERE site_id = $1`, siteID); err != nil {
			return nil, fmt.Errorf("reset search_console: delete gsc_daily: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM gsc_totals WHERE site_id = $1`, siteID); err != nil {
			return nil, fmt.Errorf("reset search_console: delete gsc_totals: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM gsc_rows WHERE site_id = $1`, siteID); err != nil {
			return nil, fmt.Errorf("reset search_console: delete gsc_rows: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM gsc_index_checks WHERE site_id = $1`, siteID); err != nil {
			return nil, fmt.Errorf("reset search_console: delete gsc_index_checks: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE gsc_connections
			   SET gsc_daily_backfilled_at = NULL, gsc_fine_filled_from = NULL, gsc_fine_complete = false, gsc_index_checked_on = NULL,
			       gsc_window_from = NULL, full_sync_requested_at = NOW()
			 WHERE site_id = $1`, siteID); err != nil {
			return nil, fmt.Errorf("reset search_console: clear daily watermark and request full re-sync: %w", err)
		}
	}

	// * Bing: bing_daily rows (keeps the connection).
	// * Bing has no full-sync flag and needs none: GetRankAndTrafficStats takes no date range, so
	// * every pass re-fetches everything Bing holds (bing/syncer.go syncConnection). Clearing
	// * last_synced_at makes the connection due on the syncer's next tick (ListBingConnectionsDueSync
	// * treats NULL as due; the syncer ticks every 6 hours).
	// * A connection parked in 'error' at its retry limit is not due whatever last_synced_at says; its
	// * data is erased and comes back when the key is connected again (ConnectBingConnection clears the
	// * error state, and the pass the connect triggers fetches everything Bing holds).
	// * A pass already running when this commits re-stamps last_synced_at; the rows it wrote before
	// * the delete stay missing until the next due pass re-fetches all of them.
	if moduleSet[ResetModuleBing] {
		if _, err := tx.ExecContext(ctx, `DELETE FROM bing_daily WHERE site_id = $1`, siteID); err != nil {
			return nil, fmt.Errorf("reset bing: delete bing_daily: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE bing_connections SET last_synced_at = NULL WHERE site_id = $1`, siteID); err != nil {
			return nil, fmt.Errorf("reset bing: make the connection due: %w", err)
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("reset site data: commit: %w", err)
	}
	return cancelled, nil
}

// * SiteRetentionInfo holds the minimum fields needed for the retention purge job.
type SiteRetentionInfo struct {
	ID                  string
	DataRetentionMonths int
}

// * ListSitesWithRetention returns every live site with its retention, its team's plan's maximum
// * (Site.DataRetentionMonths). Every plan keeps a finite period, so no site is left out.
func (c *Client) ListSitesWithRetention(ctx context.Context) ([]*SiteRetentionInfo, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `SELECT id, ` + siteRetentionPlansSQL + ` FROM sites WHERE deleted_at IS NULL`
	rows, err := c.getDB().QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("list sites with retention: %w", err)
	}
	defer rows.Close()

	var sites []*SiteRetentionInfo
	for rows.Next() {
		var s SiteRetentionInfo
		var planID, heldPlanID sql.NullString
		if err := rows.Scan(&s.ID, &planID, &heldPlanID); err != nil {
			return nil, fmt.Errorf("list sites with retention: scan: %w", err)
		}
		s.DataRetentionMonths = siteRetentionMonths(planID, heldPlanID)
		sites = append(sites, &s)
	}
	return sites, rows.Err()
}

// SyncSiteRetentionMirror writes every site's retention (its team's plan's, siteRetentionMonths) into
// sites.data_retention_months where the two differ, and returns how many rows it changed.
//
// The column is no longer a setting, and nothing in this process reads it. It is kept, as a mirror of
// the plan, for the two readers that run outside this process under database roles that cannot read
// organization_billing: pulse-daystate (pulse_daystate reads sites, nothing of billing), whose
// scheduler and per-day state purge cut at it, and the retention sweeps (pulse_retention reads
// sites.id, data_retention_months and deleted_at only), whose bot-filter ledger rule cuts at it. Left
// as the old per-site values they would delete a business site's per-day state at six months while
// its events are kept for 24. A plan change reaches them at the next sync (retention.RetentionMirror),
// and a site created since the last one carries CreateSite's literal until then, with nothing old to
// cut.
func (c *Client) SyncSiteRetentionMirror(ctx context.Context) (int64, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	rows, err := c.getDB().QueryContext(ctx, `SELECT id, data_retention_months, `+siteRetentionPlansSQL+` FROM sites`)
	if err != nil {
		return 0, fmt.Errorf("sync site retention mirror: %w", err)
	}
	var ids []string
	var months []int64
	for rows.Next() {
		var id string
		var stored int
		var planID, heldPlanID sql.NullString
		if err := rows.Scan(&id, &stored, &planID, &heldPlanID); err != nil {
			rows.Close()
			return 0, fmt.Errorf("sync site retention mirror: scan: %w", err)
		}
		if want := siteRetentionMonths(planID, heldPlanID); want != stored {
			ids = append(ids, id)
			months = append(months, int64(want))
		}
	}
	if err := rows.Close(); err != nil {
		return 0, fmt.Errorf("sync site retention mirror: close: %w", err)
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("sync site retention mirror: rows: %w", err)
	}
	if len(ids) == 0 {
		return 0, nil
	}

	// * A plan that changed between the read and this write is written as it was read; the next sync
	// * writes the new one (the guard keeps a row already right untouched, and its updated_at with it).
	res, err := c.getDB().ExecContext(ctx, `
		UPDATE sites s SET data_retention_months = v.months
		  FROM unnest($1::uuid[], $2::int[]) AS v(id, months)
		 WHERE s.id = v.id AND s.data_retention_months IS DISTINCT FROM v.months`,
		pq.Array(ids), pq.Array(months))
	if err != nil {
		return 0, fmt.Errorf("sync site retention mirror: update: %w", err)
	}
	return res.RowsAffected()
}

// * PurgeExpiredEventsBatch deletes raw events in batches to avoid long table locks.
// * This is more efficient for large retention purges as it commits frequently.
// * Returns the total number of rows deleted across all batches.
func (c *Client) PurgeExpiredEventsBatch(ctx context.Context, siteID string, cutoff time.Time, batchSize int) (int64, error) {
	if batchSize <= 0 {
		batchSize = 1000 // * Default batch size
	}

	var totalDeleted int64

	for {
		rowsDeleted, err := c.deleteEventsBatch(ctx, siteID, &cutoff, batchSize)
		if err != nil {
			return totalDeleted, fmt.Errorf("purge expired events batch: %w", err)
		}

		totalDeleted += rowsDeleted

		// * If we deleted fewer rows than the batch size, we're done
		if rowsDeleted < int64(batchSize) {
			break
		}

		// * Check for context cancellation between batches
		select {
		case <-ctx.Done():
			return totalDeleted, ctx.Err()
		default:
			// * Continue to next batch
		}
	}

	return totalDeleted, nil
}

// * TouchSitesActivity records install-health telemetry for every site that
// * produced events in a flush. It is called ONCE per event-buffer flush with
// * the distinct site IDs in that batch — never per event — so the hot ingest
// * path takes at most one extra row-touch per active site per flush interval.
// *
// * GREATEST keeps last_event_at monotonic even if two backend instances flush
// * slightly out of order; COALESCE stamps first_event_at exactly once. The
// * sites-specific updated_at trigger (migration 107) recognises an
// * activity-only update and leaves updated_at unchanged.
func (c *Client) TouchSitesActivity(ctx context.Context, siteIDs []string, seenAt time.Time) error {
	if len(siteIDs) == 0 {
		return nil
	}
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	_, err := c.getDB().ExecContext(ctx, `
		UPDATE sites
		SET last_event_at  = GREATEST(last_event_at, $2),
		    first_event_at = COALESCE(first_event_at, $2)
		WHERE id = ANY($1::uuid[]) AND deleted_at IS NULL
	`, pq.Array(siteIDs), seenAt)
	if err != nil {
		return fmt.Errorf("touch sites activity: %w", err)
	}
	return nil
}

// StalledSite is a site that installed successfully but has gone silent.
type StalledSite struct {
	ID          string
	Domain      string
	LastEventAt time.Time
	// QuietAfterHours is the threshold the site has passed: its own, or QuietAfterMaxHours while none is measured.
	QuietAfterHours int
}

// * ListStalledSites returns sites that have sent events before (first_event_at
// * is set) but whose most recent event at now is older than the site's own
// * quiet threshold (Site.QuietAfter: quiet_after_hours, QuietAfterMaxHours while
// * NULL), the rule DeriveInstallStatus applies. Ordered oldest first. Backed by
// * the idx_sites_last_event_at partial index (migration 107) through the bound
// * every threshold shares, QuietAfterMinHours.
// * The demo site is never listed: its generator writes its events, so a pause of the generator would
// * otherwise mail its team's one real member that the install went quiet (install-silent), or alert
// * the operators (install-health). The generator's own heartbeat,
// * pulse_demosite_last_success_timestamp_seconds, is what watches the generator.
func (c *Client) ListStalledSites(ctx context.Context, now time.Time) ([]StalledSite, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	rows, err := c.getDB().QueryContext(ctx, `
		SELECT id, domain, last_event_at, COALESCE(quiet_after_hours, $2)
		FROM sites
		WHERE deleted_at IS NULL
		  AND NOT is_demo
		  AND first_event_at IS NOT NULL
		  AND last_event_at IS NOT NULL
		  AND last_event_at < $1::timestamptz - make_interval(hours => $3)
		  AND last_event_at < $1::timestamptz - make_interval(hours => COALESCE(quiet_after_hours, $2))
		ORDER BY last_event_at ASC
	`, now, QuietAfterMaxHours, QuietAfterMinHours)
	if err != nil {
		return nil, fmt.Errorf("list stalled sites: %w", err)
	}
	defer rows.Close()

	var out []StalledSite
	for rows.Next() {
		var s StalledSite
		if err := rows.Scan(&s.ID, &s.Domain, &s.LastEventAt, &s.QuietAfterHours); err != nil {
			return nil, fmt.Errorf("list stalled sites: scan: %w", err)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// * VerifySite marks a site as verified
func (c *Client) VerifySite(ctx context.Context, siteID string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	result, err := c.getDB().ExecContext(ctx, `UPDATE sites SET is_verified = true WHERE id = $1 AND deleted_at IS NULL`, siteID)
	if err != nil {
		return fmt.Errorf("verify site: %w", err)
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("verify site: rows affected: %w", err)
	}

	if rowsAffected == 0 {
		return errors.New("site not found")
	}

	return nil
}

// * VerifySiteAt marks a site as verified because a request for the address host arrived, and only while the site
// * still has that address: the statement carries it. marked is false when no live site with that id has that address
// * (it was changed a moment ago, or the site is gone); that is no error, and the next request for the address the
// * site has now is the one that marks it.
func (c *Client) VerifySiteAt(ctx context.Context, siteID, host string) (marked bool, err error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	result, err := c.getDB().ExecContext(ctx, `UPDATE sites SET is_verified = true WHERE id = $1 AND domain = $2 AND deleted_at IS NULL`, siteID, host)
	if err != nil {
		return false, fmt.Errorf("verify site: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("verify site: rows affected: %w", err)
	}
	return n > 0, nil
}

// * StampFirstVisitAt records that the site takes its first visit under the address host, and reports whether it
// * may: stamped is false, and no error, when no live site with that id has that address (it was changed a moment
// * ago, or the site is gone). Ingest calls it BEFORE it accepts an event for a site whose row showed no first
// * visit, and accepts the event only on true.
// *
// * 🔴 Why the stamp is made where the visit is admitted, and not only after the event buffer's flush
// * (TouchSitesActivity, a second or so later). A site's address can be changed until its first visit
// * (ChangeSiteAddress), and a visit is hashed with the address it was admitted under. Between "ingest read the site"
// * and "the buffer stamped it" the row still said "no visit", so a change could commit there and the site would
// * end up at its new address holding a visit of the old one. This statement closes that: it is an UPDATE of the
// * site's own row that carries the address, and the change locks that same row FOR UPDATE and reads
// * first_event_at under the lock. So one of them comes first, exactly: the stamp, and the change finds the site
// * visited and refuses; or the change, and this finds another address and admits nothing.
// *
// * The stamp is the buffer's own (first_event_at keeps the first value, last_event_at the greater), made a moment
// * earlier: when the event is stored, the row is in the state the flush would have left it in. When it is not
// * (the caller found no room for it, or its write failed, after this answered true), the site is stamped with no
// * visit behind it until the event is sent again or the next one is stored; the caller says how it keeps that
// * rare (api.CreateEventHandler). A site that already has its first visit is left as it is and still answers true.
// *
// * IngestQueryTimeout, like the other database calls on the tracker's request path: a short stall of the
// * database must not turn into a wave of refused events.
func (c *Client) StampFirstVisitAt(ctx context.Context, siteID, host string, seenAt time.Time) (stamped bool, err error) {
	ctx, cancel := withTimeout(ctx, IngestQueryTimeout)
	defer cancel()

	result, err := c.getDB().ExecContext(ctx, `
		UPDATE sites
		   SET last_event_at  = GREATEST(last_event_at, $3),
		       first_event_at = COALESCE(first_event_at, $3)
		 WHERE id = $1 AND domain = $2 AND deleted_at IS NULL`, siteID, host, seenAt)
	if err != nil {
		return false, fmt.Errorf("stamp a site's first visit: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("stamp a site's first visit: rows affected: %w", err)
	}
	return n > 0, nil
}

// * DeleteSite deletes a site
//
// * Its budget is FastQueryTimeout, except after the ingest cut (Phase 4 §4A.15): the permanent delete
// * no longer empties the site's Postgres `events` rows in batches first (DeleteEventsBySiteID), so the
// * rows from before the cut go with this statement, by the foreign key's cascade, until the table is
// * dropped. Measured locally (Postgres 16, 1.5 CPU): 200,000 rows cascade in 0.63 s, so the 3 s
// * budget would refuse the permanent delete of a site with about a million pre-cut rows.
// * deleteSiteAfterCutTimeout stays under the HTTP server's 30 s write timeout.
func (c *Client) DeleteSite(ctx context.Context, siteID string) error {
	timeout := FastQueryTimeout
	if PostgresEventsRetired() {
		timeout = deleteSiteAfterCutTimeout
	}
	ctx, cancel := withTimeout(ctx, timeout)
	defer cancel()

	query := `DELETE FROM sites WHERE id = $1`

	result, err := c.getDB().ExecContext(ctx, query, siteID)
	if err != nil {
		return fmt.Errorf("delete site: %w", err)
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("delete site: rows affected: %w", err)
	}

	if rowsAffected == 0 {
		return errors.New("site not found")
	}

	return nil
}

// deleteSiteAfterCutTimeout is DeleteSite's budget after the ingest cut (see DeleteSite).
const deleteSiteAfterCutTimeout = 25 * time.Second

func (c *Client) GetSiteTimezones(ctx context.Context, siteIDs []string) (map[string]string, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()
	query := `SELECT id, COALESCE(timezone, 'UTC') FROM sites WHERE id = ANY($1)`
	rows, err := c.getDB().QueryContext(ctx, query, pq.Array(siteIDs))
	if err != nil {
		return nil, fmt.Errorf("get site timezones: %w", err)
	}
	defer rows.Close()
	result := make(map[string]string, len(siteIDs))
	for rows.Next() {
		var id, tz string
		if err := rows.Scan(&id, &tz); err != nil {
			return nil, fmt.Errorf("scan site timezone: %w", err)
		}
		result[id] = tz
	}
	return result, rows.Err()
}

// GetOrganizationIDBySiteID returns the organization_id for a site, or nil if not found.
// Used by background checkers (uptime, pagespeed) to look up the org before creating notifications.
func (c *Client) GetOrganizationIDBySiteID(ctx context.Context, siteID string) (*string, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	var orgID *string
	err := c.getDB().QueryRowContext(ctx,
		`SELECT organization_id FROM sites WHERE id = $1`, siteID,
	).Scan(&orgID)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get organization id by site id: %w", err)
	}
	return orgID, nil
}

// DeleteSitesByOrganizationID deletes all sites belonging to an organization.
// Child tables (events, goals, funnels, etc.) cascade via ON DELETE CASCADE on site_id —
// data_imports included, and every imported_* row with it through their composite
// (import_id, site_id) foreign key.
//
// The cascade is pure database and never reaches a SOURCE, so a live import's credential (a
// Google refresh token, a pasted API key) is not lost with its row: migration 195's delete
// trigger queues it in data_import_revocations in this same statement, and the import worker
// revokes it from there. The same holds for every other path that deletes a site.
func (c *Client) DeleteSitesByOrganizationID(ctx context.Context, orgID string) (int64, error) {
	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	query := `DELETE FROM sites WHERE organization_id = $1`
	result, err := c.getDB().ExecContext(ctx, query, orgID)
	if err != nil {
		return 0, fmt.Errorf("delete sites by organization: %w", err)
	}
	return result.RowsAffected()
}

// * SoftDeleteSite marks a site as soft-deleted by setting deleted_at to NOW().
//
// A soft delete keeps the rows, so it also forgets the credential of the site's analytics import
// in the same transaction (queued for revocation at its source) and fails a live import
// reconnect_required: a site nobody can see must not hold a working grant for seven days, and a
// restore must show what happened to its import (design 26-09-2026 §3.2).
func (c *Client) SoftDeleteSite(ctx context.Context, siteID string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	tx, err := c.getDB().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("soft delete site: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	query := `UPDATE sites SET deleted_at = NOW(), updated_at = NOW() WHERE id = $1 AND deleted_at IS NULL`
	result, err := tx.ExecContext(ctx, query, siteID)
	if err != nil {
		return fmt.Errorf("soft delete site: %w", err)
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("soft delete site: rows affected: %w", err)
	}
	if rowsAffected == 0 {
		return errors.New("site not found or already deleted")
	}
	if _, err := releaseSiteDataImportCredentials(ctx, tx, []string{siteID}, DataImportErrReconnectRequired); err != nil {
		return fmt.Errorf("soft delete site: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("soft delete site: commit: %w", err)
	}
	return nil
}

// * RestoreSite restores a soft-deleted site within the 7-day grace period.
func (c *Client) RestoreSite(ctx context.Context, siteID string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	query := `
		UPDATE sites SET deleted_at = NULL, updated_at = NOW()
		WHERE id = $1 AND deleted_at IS NOT NULL AND deleted_at > NOW() - INTERVAL '7 days'
	`
	result, err := c.getDB().ExecContext(ctx, query, siteID)
	if err != nil {
		return fmt.Errorf("restore site: %w", err)
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("restore site: rows affected: %w", err)
	}
	if rowsAffected == 0 {
		return errors.New("site not found or grace period expired")
	}
	return nil
}

// * ListSoftDeletedSitesByOrganizationID returns soft-deleted sites within the 7-day grace period for an organization.
func (c *Client) ListSoftDeletedSitesByOrganizationID(ctx context.Context, organizationID string) ([]*Site, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `
		SELECT ` + siteColumns + `
		FROM sites
		WHERE organization_id = $1 AND deleted_at IS NOT NULL AND deleted_at > NOW() - INTERVAL '7 days'
		ORDER BY deleted_at DESC
	`

	rows, err := c.getDB().QueryContext(ctx, query, organizationID)
	if err != nil {
		return nil, fmt.Errorf("list soft-deleted sites by organization id: %w", err)
	}
	defer rows.Close()

	var sites []*Site
	for rows.Next() {
		site, err := scanSiteRow(rows)
		if err != nil {
			return nil, fmt.Errorf("list soft-deleted sites by organization id: scan: %w", err)
		}
		sites = append(sites, site)
	}

	return sites, rows.Err()
}

// * IsDomainSoftDeletedInOrg checks whether a domain is held by a soft-deleted
// * site belonging to a SPECIFIC organization — i.e. one the caller can actually
// * restore or permanently delete. The global IsDomainSoftDeleted cannot tell a
// * user's own pending-deletion (actionable) from another org's (which reads as
// * an unavailable domain, since restore is org-scoped).
func (c *Client) IsDomainSoftDeletedInOrg(ctx context.Context, domain, orgID string) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	var exists bool
	query := `SELECT EXISTS(SELECT 1 FROM sites WHERE domain = $1 AND deleted_at IS NOT NULL AND organization_id = $2)`
	err := c.getDB().QueryRowContext(ctx, query, domain, orgID).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("check soft-deleted domain in org: %w", err)
	}
	return exists, nil
}

// * IsDomainSoftDeleted checks if a domain is held by a soft-deleted site.
func (c *Client) IsDomainSoftDeleted(ctx context.Context, domain string) (bool, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	var exists bool
	query := `SELECT EXISTS(SELECT 1 FROM sites WHERE domain = $1 AND deleted_at IS NOT NULL)`
	err := c.getDB().QueryRowContext(ctx, query, domain).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("check soft-deleted domain: %w", err)
	}
	return exists, nil
}

// * ListExpiredSoftDeletedSites returns all soft-deleted sites past the 7-day grace period (for the global purge job).
func (c *Client) ListExpiredSoftDeletedSites(ctx context.Context) ([]*Site, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	query := `
		SELECT ` + siteColumns + `
		FROM sites
		WHERE deleted_at IS NOT NULL AND deleted_at <= NOW() - INTERVAL '7 days'
	`

	rows, err := c.getDB().QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("list expired soft-deleted sites: %w", err)
	}
	defer rows.Close()

	var sites []*Site
	for rows.Next() {
		site, err := scanSiteRow(rows)
		if err != nil {
			return nil, fmt.Errorf("list expired soft-deleted sites: scan: %w", err)
		}
		sites = append(sites, site)
	}

	return sites, rows.Err()
}

// UpdateSiteFramework stores the detected CMS/framework slug for a site.
// * NULLIF, not a bare assignment: clearing the platform must store NULL, the
// * column's own "unknown". Writing ” would create a second unset value that
// * every reader then has to special-case — the empty-string sentinel that
// * already cost this codebase 98 days of mis-bucketed daily_stats when a
// * blanked timezone silently meant UTC.
//
// 🔴 For a platform that was DETECTED at a site's address, use UpdateDetectedSiteFramework. This one is a person's
// own pick, which is about the site and not about an address.
func (c *Client) UpdateSiteFramework(ctx context.Context, siteID, framework string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	_, err := c.getDB().ExecContext(ctx,
		`UPDATE sites SET detected_framework = NULLIF($1, ''), updated_at = NOW() WHERE id = $2 AND deleted_at IS NULL`,
		framework, siteID)
	return err
}

// * UpdateDetectedSiteFramework stores the platform that was detected at host, and only while the site still has that
// * address: the statement carries it. A detection of the address a site left changes nothing (the site's address
// * can change until its first visit, and that change forgets the detected platform: ChangeSiteAddress). Writing
// * nothing is no error.
func (c *Client) UpdateDetectedSiteFramework(ctx context.Context, siteID, host, framework string) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()
	_, err := c.getDB().ExecContext(ctx,
		`UPDATE sites SET detected_framework = NULLIF($1, ''), updated_at = NOW() WHERE id = $2 AND domain = $3 AND deleted_at IS NULL`,
		framework, siteID, host)
	return err
}

// ParsedPageRules unmarshals the site's page_rules JSON into a slice of pagerules.Rule.
func (s *Site) ParsedPageRules() []pagerules.Rule {
	if len(s.PageRules) == 0 {
		return nil
	}
	var rules []pagerules.Rule
	if err := json.Unmarshal(s.PageRules, &rules); err != nil {
		return nil
	}
	return rules
}

// ParsedLearnedDynamicParents unmarshals the site's learned_dynamic_parents JSON (migration 202,
// PULSE-128) into a slice of pagerules.LearnedDynamicParent, the same pattern as
// ParsedPageRules — re-unmarshalled on every call rather than cached, matching that method's
// cost characteristics on the ingest hot path.
func (s *Site) ParsedLearnedDynamicParents() []pagerules.LearnedDynamicParent {
	if len(s.LearnedDynamicParents) == 0 {
		return nil
	}
	var learned []pagerules.LearnedDynamicParent
	if err := json.Unmarshal(s.LearnedDynamicParents, &learned); err != nil {
		return nil
	}
	return learned
}

// UpdateSiteLearnedDynamicParents overwrites sites.learned_dynamic_parents wholesale.
//
// This is the path-cardinality job's own write path — never called from a customer-facing
// handler. The job itself enforces "never un-learn" (design §3.1) by only ever appending to the
// slice it read before calling this; the write here is a plain replace, not an atomic append, on
// purpose: the job holds no lock across sites and a read-modify-write from Go is the simplest
// thing that is still correct, because nothing else in the estate writes this column.
func (c *Client) UpdateSiteLearnedDynamicParents(ctx context.Context, siteID string, learned []pagerules.LearnedDynamicParent) error {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	if learned == nil {
		learned = []pagerules.LearnedDynamicParent{}
	}
	payload, err := json.Marshal(learned)
	if err != nil {
		return fmt.Errorf("update site learned dynamic parents: marshal: %w", err)
	}

	_, err = c.getDB().ExecContext(ctx,
		`UPDATE sites SET learned_dynamic_parents = $1, updated_at = NOW() WHERE id = $2 AND deleted_at IS NULL`,
		payload, siteID)
	if err != nil {
		return fmt.Errorf("update site learned dynamic parents: %w", err)
	}
	return nil
}

// ActiveSiteIDs returns the ids of every site that is not soft-deleted.
//
// It exists so the fingerprint sweeps can be SITE-SCOPED. Those sweeps used to take a hash alone
// and enumerate one device configuration's sessions across every customer at once — a cross-site
// record assembled in memory, in a product whose published policy says it does not engage in
// cross-site tracking. Iterating tenants and asking a per-tenant question produces the identical
// detection with no such object at any point.
//
// The estate is 11 sites, so the cost of the loop is not a consideration; if it ever is, the answer
// is to scope by the sites a verdict's scope already names, not to go back to one query.
func (c *Client) ActiveSiteIDs(ctx context.Context) ([]string, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	rows, err := c.getDB().QueryContext(ctx, `SELECT id FROM sites WHERE deleted_at IS NULL ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("active site ids: %w", err)
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("active site ids scan: %w", err)
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
