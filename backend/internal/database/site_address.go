package database

import (
	"context"
	"fmt"

	"github.com/lib/pq"
)

// AddressHolder says who holds an address that a team wants for a site
// (an internal note, 3.2 and 3.3).
type AddressHolder int

const (
	// AddressFree: no site has the address or its "www." twin.
	AddressFree AddressHolder = iota
	// AddressYours: a live site of the asking team has it.
	AddressYours
	// AddressPendingYours: a site of the asking team that waits to be deleted has it. The team can restore
	// that site or delete it for good.
	AddressPendingYours
	// AddressTaken: a site of another team has it, live or waiting to be deleted. Which team is never said.
	AddressTaken
)

// SiteAddressHolder reads who holds host. An address and its "www." twin are one address here, as they are
// at ingest when only one of the two is registered (wwwTwin): with www.example.com registered, example.com
// is held too. host is a site's address as sitescan.SiteHost returns it.
//
// siteID is the holding site's id, only for AddressYours and AddressPendingYours (a site of the asking team in the bin,
// which the team can restore: the app's look-up offers "Restore it" for it); never another team's. exceptSiteID leaves
// one site out of the reading ("" for none): a site that asks about its own address.
//
// When several sites hold the pair (the two spellings registered before the twin counted), the asking team's
// live site answers first, then its site that waits to be deleted (the one deleted last), then anybody else's.
func (c *Client) SiteAddressHolder(ctx context.Context, host, orgID, exceptSiteID string) (holder AddressHolder, siteID string, err error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	addresses := []string{host}
	if twin, ok := wwwTwin(host); ok {
		addresses = append(addresses, twin)
	}
	rows, err := c.getDB().QueryContext(ctx,
		`SELECT id::text, COALESCE(organization_id::text, ''), deleted_at IS NOT NULL
		   FROM sites
		  WHERE domain = ANY($1) AND id::text <> $2
		  ORDER BY deleted_at DESC NULLS LAST, id`,
		pq.Array(addresses), exceptSiteID)
	if err != nil {
		return AddressFree, "", fmt.Errorf("read the holder of a site address: %w", err)
	}
	defer rows.Close()

	holder = AddressFree
	for rows.Next() {
		var id, org string
		var pending bool
		if err := rows.Scan(&id, &org, &pending); err != nil {
			return AddressFree, "", fmt.Errorf("read the holder of a site address: %w", err)
		}
		switch {
		case org == orgID && orgID != "" && !pending:
			holder, siteID = AddressYours, id
		case org == orgID && orgID != "" && pending:
			if holder != AddressYours && holder != AddressPendingYours {
				holder, siteID = AddressPendingYours, id
			}
		default:
			if holder == AddressFree {
				holder = AddressTaken
			}
		}
	}
	if err := rows.Err(); err != nil {
		return AddressFree, "", fmt.Errorf("read the holder of a site address: %w", err)
	}
	return holder, siteID, nil
}
