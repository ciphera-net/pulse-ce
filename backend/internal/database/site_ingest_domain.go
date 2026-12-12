package database

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"strings"
)

// * GetSiteForIngestDomain resolves the site an ingested event's claimed domain names: the site registered under
// * exactly that domain, else the one registered under its www twin (wwwTwin: "www.x.com" <-> "x.com"). (nil, nil)
// * when neither names a live site.
// *
// * 🔴 Why the twin (an internal note): ingest matched the claim exactly, so
// * a site registered as x.com whose tag claims www.x.com (the WordPress plugin's default domain before 1.4.1, a
// * hand-edited snippet, a tag manager) lost every event to a 404 that nothing attributed to the site. The tracker's
// * own auto-detection drops one leading "www.", so a site registered as www.x.com loses its events the same way the
// * other way round.
// *
// * The rules, each deliberate:
// *  - The exact match wins: x.com and www.x.com may both be registered, by different workspaces.
// *  - A claim whose exact site is pending deletion is refused (nil), as before, even when its twin is live: a
// *    deleted site's traffic must not be handed to a twin another workspace may hold.
// *  - One round trip whatever the outcome, so an unknown domain costs the database what it did before.
// *
// * GetSiteByDomain stays exact: site creation's "domain taken" check and framework detection mean the exact domain.
func (c *Client) GetSiteForIngestDomain(ctx context.Context, domain string) (*Site, error) {
	ctx, cancel := withTimeout(ctx, IngestQueryTimeout)
	defer cancel()

	twin, ok := wwwTwin(domain)
	if !ok {
		twin = domain
	}
	// * The exact spelling first, and within one spelling a live row first. sites_domain_key is a full unique index
	// * today, so each spelling names at most one row, live or deleted; the second key keeps the answer right if it
	// * ever becomes partial (a domain re-registered while its old site is pending deletion). deleted_at is read, not
	// * filtered, so the pending-deletion rule above can see an exact row.
	query := `SELECT ` + siteColumns + ` FROM sites WHERE domain IN ($1, $2)
		ORDER BY domain = $1 DESC, deleted_at IS NULL DESC LIMIT 1`

	site, err := scanSiteRow(c.getDB().QueryRowContext(ctx, query, domain, twin))
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("get site for ingest domain: %w", err)
	}
	if site.DeletedAt != nil {
		return nil, nil
	}
	return site, nil
}

// * wwwTwin is the other spelling of a domain under the convention the tracker applies
// * (location.hostname.replace(/^www\./, "")) and ingestnorm.IsOwnHost compares by: one leading "www." taken off, or
// * put on. ok is false when there is no such domain: the rest would have no dot ("www.com", "localhost"), or the
// * claim is an IP address. The claim arrives lower-cased and trimmed (api.CreateEventHandler).
func wwwTwin(domain string) (string, bool) {
	if domain == "" || net.ParseIP(domain) != nil {
		return "", false
	}
	if rest, found := strings.CutPrefix(domain, "www."); found {
		if !strings.Contains(rest, ".") {
			return "", false
		}
		return rest, true
	}
	if !strings.Contains(domain, ".") {
		return "", false
	}
	return "www." + domain, true
}
