package database

import "time"

// StalledInstall is one site that was added and has never stored an event (GetInstallNeverStarted).
type StalledInstall struct {
	SiteID         string
	OrganizationID string
	Domain         string
	CreatedAt      time.Time
	// Verified is sites.is_verified. Ingest sets it on the first event that reaches it for the site, BEFORE
	// Cerberus, the hard ceiling or a rate limit can drop that event (autoVerifySite in internal/api/events.go),
	// and the setup page sets it only once the server reports the site reporting. So a verified site with no
	// first_event_at is one Pulse HEARD from and stored nothing of.
	Verified bool
	// Dropped is every event of the site that reached ingest and was not stored, summed per
	// site_ingest_drops reason. Empty when nothing was dropped. The table keeps 2026-08-28 onwards and a
	// candidate is at most a few days old, so this is the site's whole life.
	//
	// 🔴 THE KEYS ARE THE INTERNAL DROP TAXONOMY, which migration 166 marks operator-only, never to be served
	// to a site owner. The lifecycle path reduces them to a coarse class (classifyInstallTraffic); no key
	// enters a payload.
	Dropped map[string]int64
	// SiteKey is sites.site_key (migration 289), which the script the install reminders print carries for the teams
	// with the setup-flow beta (08-12-2026). Read by GetInstallNeverStarted; "" elsewhere.
	SiteKey string
}
