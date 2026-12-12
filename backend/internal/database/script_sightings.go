package database

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"time"
)

// * site_script_sightings (migration 290) is where a site's tracking script ran while ingest refused its visits:
// * one row per site and host. internal/sitesightings writes it off the ingest path and the install status reads it
// * (api.GetSiteInstallStatusHandler, seen_on).
// *
// * 🔑 A row is a HINT, never a fact: the host is whatever a request's Origin (or Referer) said, and anybody can post
// * an event that names a site and any Origin. Nothing may act on a row without checking the address itself first.

// The two kinds of host (the table's CHECK).
const (
	// SightingKindOther is a host on the public internet: another domain, a staging host.
	SightingKindOther = "other"
	// SightingKindLocal is a page on the person's own machine or network.
	SightingKindLocal = "local"
)

// MaxSightingsPerSite is how many hosts a site keeps: the most recently seen. The host is whatever a request says,
// so the count has to be bounded here and not by what arrives.
const MaxSightingsPerSite = 8

// MaxSightingHostLen is the longest host kept, the longest a DNS name can be (the table's CHECK).
const MaxSightingHostLen = 253

// ScriptSighting is one host a site's tag was seen on while its visits were refused.
type ScriptSighting struct {
	SiteID      string    `json:"-"`
	Host        string    `json:"host"`
	Kind        string    `json:"kind"`
	FirstSeenAt time.Time `json:"first_seen_at"`
	LastSeenAt  time.Time `json:"last_seen_at"`
	// Events is how many refused events named the host. In a batch on its way to the table it is the count to add.
	Events int64 `json:"events"`
}

// FlushScriptSightings applies a batch of sightings.
//
// 🔴 THE WHOLE BATCH IS ONE TRANSACTION, for FlushIngestDrops' reason: the upsert ADDS to events, and the recorder
// retries a failed flush by re-submitting the same batch, which is only right when a failure left nothing applied.
//
// Per sighting: an upsert that adds its events and widens the seen window, skipped when the site no longer exists
// (a site hard-deleted between the refusal and the flush would otherwise fail the foreign key and, with it, every
// other site's rows in the batch, on every retry). Then, for each site in the batch, every host beyond the
// MaxSightingsPerSite most recently seen is deleted, so a flood of made-up hosts cannot grow a site's rows.
//
// 🔴 ONE FLUSH OF A SITE AT A TIME, and in one order (R92, 12-12-2026). Every replica runs a recorder, and each
// builds its batch from a map. Two flushes of the same site deadlocked two ways: upserting the same rows in opposite
// orders, and trimming, where each one's trim deletes a host the other's upsert holds. Postgres ended one of the two
// transactions; nothing was lost (the recorder puts a failed batch back), but a whole flush failed for it. So the
// flush first takes the advisory lock of each of its sites (lockScriptSightingSites), in site order, before it
// touches a row: a second flush of a site waits for the first to end. Its rows are written in that order too, by
// site and then host (sightingsInLockOrder).
func (c *Client) FlushScriptSightings(ctx context.Context, batch []ScriptSighting) error {
	if len(batch) == 0 {
		return nil
	}
	batch = sightingsInLockOrder(batch)

	ctx, cancel := withTimeout(ctx, BackgroundQueryTimeout)
	defer cancel()

	tx, err := c.getDB().BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin script sightings flush: %w", err)
	}
	// * A no-op after a successful Commit; on any other way out it is what keeps the batch all-or-nothing.
	defer func() { _ = tx.Rollback() }()

	if err := lockScriptSightingSites(ctx, tx, sitesOfSightings(batch)); err != nil {
		return err
	}

	upsert, err := tx.PrepareContext(ctx, `
		INSERT INTO site_script_sightings (site_id, host, kind, first_seen_at, last_seen_at, events)
		SELECT $1::uuid, $2::text, $3::text, $4::timestamptz, $5::timestamptz, $6::bigint
		WHERE EXISTS (SELECT 1 FROM sites WHERE id = $1::uuid)
		ON CONFLICT (site_id, host) DO UPDATE SET
			kind          = EXCLUDED.kind,
			first_seen_at = LEAST(site_script_sightings.first_seen_at, EXCLUDED.first_seen_at),
			last_seen_at  = GREATEST(site_script_sightings.last_seen_at, EXCLUDED.last_seen_at),
			events        = site_script_sightings.events + EXCLUDED.events
	`)
	if err != nil {
		return fmt.Errorf("prepare script sightings flush: %w", err)
	}
	defer func() { _ = upsert.Close() }()

	// * The sites to trim, in the batch's order: by site, like the upserts.
	var sites []string
	for _, s := range batch {
		// * A row the table's CHECKs would refuse aborts the transaction and takes every other site's rows with it.
		// * The recorder never produces one; skipping instead of trusting that keeps one impossible row from costing
		// * a whole flush.
		if s.Events <= 0 || s.Host == "" || len(s.Host) > MaxSightingHostLen || s.LastSeenAt.Before(s.FirstSeenAt) ||
			(s.Kind != SightingKindOther && s.Kind != SightingKindLocal) {
			continue
		}
		if _, err := upsert.ExecContext(ctx, s.SiteID, s.Host, s.Kind, s.FirstSeenAt.UTC(), s.LastSeenAt.UTC(), s.Events); err != nil {
			return fmt.Errorf("flush script sighting (site=%s): %w", s.SiteID, err)
		}
		if n := len(sites); n == 0 || sites[n-1] != s.SiteID {
			sites = append(sites, s.SiteID)
		}
	}

	for _, siteID := range sites {
		if _, err := tx.ExecContext(ctx, trimScriptSightingsSQL, siteID, MaxSightingsPerSite); err != nil {
			return fmt.Errorf("trim script sightings (site=%s): %w", siteID, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit script sightings flush: %w", err)
	}
	return nil
}

// trimScriptSightingsSQL deletes every host of the site $1 beyond its $2 most recently seen.
const trimScriptSightingsSQL = `
	DELETE FROM site_script_sightings
	WHERE site_id = $1::uuid AND host NOT IN (
		SELECT host FROM site_script_sightings
		WHERE site_id = $1::uuid
		ORDER BY last_seen_at DESC, host
		LIMIT $2
	)
`

// scriptSightingsLockClass is the namespace of a site's script-sightings lock: the first argument of the two-int32
// pg_advisory_xact_lock form, the second being hashtext(site_id). Distinct from every other class (organizations.go
// lists 4207 to 4212; mcpGrantLockClass and siteConnectionsLockClass are far apart from these).
const scriptSightingsLockClass = 4213

// lockScriptSightingSites takes, in tx, the script-sightings lock of each site in sites, in the order given (by
// site: sitesOfSightings), each held until tx ends. Taken before a flush touches a row, so a flush never waits for a
// site's lock while it holds another site's rows.
func lockScriptSightingSites(ctx context.Context, tx *sql.Tx, sites []string) error {
	for _, siteID := range sites {
		if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1, hashtext($2))`, scriptSightingsLockClass, siteID); err != nil {
			return fmt.Errorf("lock the script sightings of a site (site=%s): %w", siteID, err)
		}
	}
	return nil
}

// sitesOfSightings is the distinct sites of a batch in lock order, for a batch in lock order (sightingsInLockOrder).
func sitesOfSightings(batch []ScriptSighting) []string {
	var sites []string
	for _, s := range batch {
		if n := len(sites); n == 0 || sites[n-1] != s.SiteID {
			sites = append(sites, s.SiteID)
		}
	}
	return sites
}

// sightingsInLockOrder is batch sorted by site and then host, a copy: the order FlushScriptSightings takes its rows'
// locks in.
func sightingsInLockOrder(batch []ScriptSighting) []ScriptSighting {
	out := append([]ScriptSighting(nil), batch...)
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].SiteID != out[j].SiteID {
			return out[i].SiteID < out[j].SiteID
		}
		return out[i].Host < out[j].Host
	})
	return out
}

// ListScriptSightings returns the hosts a site's tag was seen on since `since`, most recently seen first, at most
// MaxSightingsPerSite.
func (c *Client) ListScriptSightings(ctx context.Context, siteID string, since time.Time) ([]ScriptSighting, error) {
	ctx, cancel := withTimeout(ctx, FastQueryTimeout)
	defer cancel()

	rows, err := c.getDB().QueryContext(ctx, `
		SELECT host, kind, first_seen_at, last_seen_at, events
		FROM site_script_sightings
		WHERE site_id = $1 AND last_seen_at >= $2
		ORDER BY last_seen_at DESC, host
		LIMIT $3
	`, siteID, since.UTC(), MaxSightingsPerSite)
	if err != nil {
		return nil, fmt.Errorf("list script sightings: %w", err)
	}
	defer rows.Close()

	out := []ScriptSighting{}
	for rows.Next() {
		s := ScriptSighting{SiteID: siteID}
		if err := rows.Scan(&s.Host, &s.Kind, &s.FirstSeenAt, &s.LastSeenAt, &s.Events); err != nil {
			return nil, fmt.Errorf("scan script sighting: %w", err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate script sightings: %w", err)
	}
	return out, nil
}

// DeleteStaleScriptSightings deletes every sighting last seen before cutoff, and returns how many went. The table
// holds at most MaxSightingsPerSite rows a site, so one statement is enough: no batching.
func (c *Client) DeleteStaleScriptSightings(ctx context.Context, cutoff time.Time) (int64, error) {
	ctx, cancel := withTimeout(ctx, BackgroundQueryTimeout)
	defer cancel()

	res, err := c.getDB().ExecContext(ctx, `DELETE FROM site_script_sightings WHERE last_seen_at < $1`, cutoff.UTC())
	if err != nil {
		return 0, fmt.Errorf("delete stale script sightings: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("rows affected deleting script sightings: %w", err)
	}
	return n, nil
}
