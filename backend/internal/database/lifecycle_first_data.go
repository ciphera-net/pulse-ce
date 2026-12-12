package database

import "time"

// OrgFirstData is one workspace whose first data has just landed, with the site
// that produced it (GetOrgFirstData).
type OrgFirstData struct {
	OrganizationID string
	SiteID         string
	Domain         string
	FirstEventAt   time.Time
	// OnlySiteDomain is the domain of the workspace's only live site that is not the demo, "" when it has several
	// (ask 18, 29-11-2026): the email then names the site instead of "your sites".
	OnlySiteDomain string
}
