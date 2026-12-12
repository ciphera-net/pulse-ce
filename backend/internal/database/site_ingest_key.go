package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// SiteKeyLen is the length of a site's key (sites.site_key, migration 289): 16 characters of 0-9a-f.
const SiteKeyLen = 16

// IsSiteKey reports whether s has the shape of a site's key: exactly SiteKeyLen characters of 0-9a-f, the shape
// migration 289's CHECK holds every stored key to. Anything else is no key at all, whatever a tag carried.
//
// A loop and not a regular expression: ingest asks this on a request's way in.
func IsSiteKey(s string) bool {
	if len(s) != SiteKeyLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// GetSiteForIngestKey resolves the live site a tracking script's key names (sites.site_key). (nil, nil) when no
// live site has it: a key no site was ever given, or the key of a site pending deletion, whose traffic ingest
// refuses whichever way it is named (GetSiteForIngestDomain's rule for a deleted exact match).
//
// 🔴 The key is proof of nothing: it stands in the site's page source. The caller still admits the visit by the
// page's own address (api.CreateEventHandler); this only says which site a tag meant when its claimed domain names
// none that admits the page.
//
// A string that is not a key costs no round trip.
func (c *Client) GetSiteForIngestKey(ctx context.Context, key string) (*Site, error) {
	if !IsSiteKey(key) {
		return nil, nil
	}
	ctx, cancel := withTimeout(ctx, IngestQueryTimeout)
	defer cancel()

	query := `SELECT ` + siteColumns + ` FROM sites WHERE site_key = $1 AND deleted_at IS NULL`

	site, err := scanSiteRow(c.getDB().QueryRowContext(ctx, query, key))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("get site for ingest key: %w", err)
	}
	return site, nil
}
