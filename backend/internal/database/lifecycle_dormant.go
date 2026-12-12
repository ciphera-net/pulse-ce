package database

import "time"

// DormantOrg is one workspace that had data and has gone quiet across every
// site it owns (GetOrgDormancy).
type DormantOrg struct {
	OrganizationID string
	LastEventAt    time.Time
	// OnlySiteDomain is the domain of the workspace's only live site that is not the demo, "" when it has several
	// (ask 18, 29-11-2026): the email then names the site instead of "your sites".
	OnlySiteDomain string
}
