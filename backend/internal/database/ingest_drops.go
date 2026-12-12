package database

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"

	"github.com/ciphera/pulse-backend/internal/metrics"
)

// * site_ingest_drops is the per-site answer to "are this customer's events
// * being rejected?" — the most common support question that had no
// * instrument. `install_status` cannot distinguish "never installed" from
// * "arriving and refused"; both read as absence. This does.
// *
// * Decision D5 (28-08-2026): a Postgres table rather than a `site_id`
// * label on the existing Prometheus counter, because that label's cardinality
// * would grow with the customer base forever, for a question one operator asks
// * about one site occasionally.
// *
// * 🔑 HOURLY UTC BUCKETS, RESOLVED TO SITE-LOCAL DAYS ON READ. Deliberately
// * the opposite of daily_stats, whose rows are bucketed by the timezone the
// * site had when the row was WRITTEN — so a timezone change silently
// * re-buckets its whole history. Storing the instant and converting at read
// * time means a timezone change needs no recompute and cannot corrupt
// * anything, which is the conclusion the uptime rebuild reached the hard way.

// * IngestDropBucket is one (site, hour, reason) count on its way to the table.
// * The recorder in internal/ingestdrops accumulates these in memory; nothing
// * on the ingest hot path writes to Postgres.
type IngestDropBucket struct {
	SiteID string
	// * Host is the address the site had when these events were refused (Site.Domain as ingest read it). The count
	// * is stored only while the site still has it (FlushIngestDrops), so a bucket that names none is never stored.
	Host       string
	BucketHour time.Time
	Reason     string
	Drops      int64
}

// * SiteIngestDropDay is one site-local calendar day of drops, one entry per
// * reason. Days with no drops are absent — the read path does not zero-fill,
// * because a support answer of "nothing was rejected that day" and "we have no
// * data for that day" are different answers and the caller must be able to
// * tell them apart.
type SiteIngestDropDay struct {
	Day    string           `json:"day"` // YYYY-MM-DD in the SITE's timezone
	Total  int64            `json:"total"`
	Byreas map[string]int64 `json:"by_reason"`
}

// * FlushIngestDrops applies a batch of accumulated counts.
// *
// * 🔴 THE WHOLE BATCH IS ONE TRANSACTION, AND THAT IS LOAD-BEARING. The UPSERT
// * ADDS to `drops`, so applying the same batch twice double-counts. The
// * recorder retries a failed flush by re-submitting the same batch — which is
// * only safe because a failure here leaves NOTHING applied. Splitting this into
// * per-row statements would make a partial failure poison every subsequent
// * retry, the same shape as the dedup retry harness that was found poisoning
// * itself (pulse-backend #412).
// *
// * 🔴 EACH SITE'S ROW IS HELD FIRST, WITH THE ADDRESS ITS COUNTS WERE MADE UNDER, AND NEVER WAITED FOR
// * (04-12-2026). The first statement takes a key-share lock on every site of the batch whose address is still the
// * one its bucket names and whose row nobody holds for a change or a deletion, in id order; only those sites'
// * buckets are then written, in (site, hour, reason) order. Three reasons, one statement:
// *
// *  1. A count is stored only while the site still has the address it was counted under. A site's address can be
// *     changed until its first visit, and that change deletes the site's counts (ChangeSiteAddress): a count made
// *     before it and flushed after it would put them back. The change takes FOR UPDATE on the same row, which a
// *     key-share lock conflicts with, so either this comes first and the change's own delete then takes the rows
// *     written here with it, or the change holds the row and this leaves the site out. A site that is gone is
// *     left out the same way, where its bucket used to fail the whole flush on the foreign key, again at every
// *     retry.
// *  2. The order of locks. Without it this transaction locked a counts row first (an update of an existing
// *     bucket checks no foreign key) and the site's row afterwards (the insert of a new bucket does), while the
// *     change locks the site's row first and the counts rows afterwards: two orders, a deadlock, and Postgres
// *     ends one of the two after a second. Site first, here as there, and the counts rows in one order for every
// *     pod that flushes.
// *  3. It waits for nobody (SKIP LOCKED). A batch names many sites, of many teams. Waiting for one row while
// *     holding the others made two faults: a deadlock with anything that takes several sites' rows in an order
// *     of its own (a team's deletion deletes its sites in the order the table gives them), and a flush that had
// *     to wait for one site's deletion (a cascade: up to 8 seconds for a team's sites, up to 25 for one site's
// *     permanent deletion) and held every other site of its batch meanwhile, so that a change of THEIR address
// *     waited and failed. A flush now holds a row for milliseconds and stands in nobody's way for longer.
// *
// * What that costs, said plainly: a site whose row is held at that moment loses this flush's counts, also when
// * whoever held it gives up (a change that is refused under its lock, a deletion that fails). Counts of dropped
// * visits are a help for support and for the install reminder, never a bill; half a minute of them for a site in
// * the middle of being changed or deleted is the price of never standing in a person's way.
// *
// * Returns the number of buckets applied. A bucket that was left out for its site (another address, gone, or held)
// * is no error: it is counted in pulse_ingest_drops_left_address_total. A bucket the recorder cannot make (no
// * count, an id that is no id) is skipped and not counted anywhere.
func (c *Client) FlushIngestDrops(ctx context.Context, buckets []IngestDropBucket) (int, error) {
	if len(buckets) == 0 {
		return 0, nil
	}

	ctx, cancel := withTimeout(ctx, BackgroundQueryTimeout)
	defer cancel()

	// * What there is to write, each bucket under its site's id as Postgres spells it. A zero or negative count
	// * would violate the table's CHECK and abort the whole transaction, taking every other site's counts with it,
	// * and so would a site id that is no UUID. The recorder produces neither; skipping rather than trusting that
	// * keeps one impossible bucket from costing a whole flush.
	type siteAt struct{ id, host string }
	write := make([]IngestDropBucket, 0, len(buckets))
	asked := map[siteAt]struct{}{}
	var ids, hosts []string
	for _, b := range buckets {
		if b.Drops <= 0 {
			continue
		}
		id, err := uuid.Parse(b.SiteID)
		if err != nil {
			continue
		}
		b.SiteID = id.String()
		b.BucketHour = b.BucketHour.UTC().Truncate(time.Hour)
		write = append(write, b)
		at := siteAt{b.SiteID, b.Host}
		if _, ok := asked[at]; !ok {
			asked[at] = struct{}{}
			ids, hosts = append(ids, at.id), append(hosts, at.host)
		}
	}
	if len(write) == 0 {
		return 0, nil
	}
	sort.Slice(write, func(i, j int) bool {
		a, b := write[i], write[j]
		if a.SiteID != b.SiteID {
			return a.SiteID < b.SiteID
		}
		if !a.BucketHour.Equal(b.BucketHour) {
			return a.BucketHour.Before(b.BucketHour)
		}
		return a.Reason < b.Reason
	})

	// * READ COMMITTED, said out loud: the lock reads each row as it is committed when the statement meets it, so
	// * a site whose address was changed a moment ago is read at its new one.
	tx, err := c.getDB().BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return 0, fmt.Errorf("begin ingest drop flush: %w", err)
	}
	// * Rollback is a no-op after a successful Commit, so this is safe
	// * unconditionally and guarantees the all-or-nothing property above even on
	// * a panic or an early return.
	defer func() { _ = tx.Rollback() }()

	held, err := holdSitesAtAddress(ctx, tx, ids, hosts)
	if err != nil {
		return 0, fmt.Errorf("ingest drop flush: %w", err)
	}

	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO site_ingest_drops (site_id, bucket_hour, reason, drops)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (site_id, bucket_hour, reason)
		DO UPDATE SET drops = site_ingest_drops.drops + EXCLUDED.drops
	`)
	if err != nil {
		return 0, fmt.Errorf("prepare ingest drop flush: %w", err)
	}
	defer func() { _ = stmt.Close() }()

	applied, leftOut := 0, 0
	for _, b := range write {
		if _, ok := held[siteAt{b.SiteID, b.Host}]; !ok {
			leftOut++
			continue
		}
		if _, err := stmt.ExecContext(ctx, b.SiteID, b.BucketHour, b.Reason, b.Drops); err != nil {
			return 0, fmt.Errorf("flush ingest drop (site=%s reason=%s): %w", b.SiteID, b.Reason, err)
		}
		applied++
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit ingest drop flush: %w", err)
	}
	if leftOut > 0 {
		metrics.IngestDropsLeftAddress.Add(float64(leftOut))
	}
	return applied, nil
}

// * holdSitesAtAddress takes a key-share lock, for the rest of tx, on every site named by ids whose address is the
// * one at the same place in hosts, in id order, and returns those it holds. A site whose address is another by
// * now, or that is gone, is not in the answer, and neither is one whose row is held for a change of address or a
// * deletion at this moment: SKIP LOCKED, so this never waits (FlushIngestDrops says why). What conflicts with a
// * key-share lock is FOR UPDATE, a delete, and an update of a KEY column: a column of a unique index that a
// * foreign key could point at, so not of a partial index and not of one on an expression. For a site those are
// * the id, the address (sites_domain_key), the user id together with the slug (idx_sites_user_slug) and the site
// * key (sites_site_key_key); is_demo is none of them, its unique rule is partial. Of all the statements that
// * update a site only the change of address sets one of them (the address and the slug), under its own FOR
// * UPDATE. An ordinary update of a site (its last visit, its settings) does not conflict, and neither does
// * another flush: a site that is merely busy is never left out.
func holdSitesAtAddress(ctx context.Context, tx *sql.Tx, ids, hosts []string) (map[struct{ id, host string }]struct{}, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT s.id::text, s.domain
		  FROM sites s
		  JOIN unnest($1::uuid[], $2::text[]) AS w(id, host) ON s.id = w.id AND s.domain = w.host
		 ORDER BY s.id
		   FOR KEY SHARE OF s SKIP LOCKED`, pq.Array(ids), pq.Array(hosts))
	if err != nil {
		return nil, fmt.Errorf("hold the sites at their addresses: %w", err)
	}
	defer func() { _ = rows.Close() }()

	held := map[struct{ id, host string }]struct{}{}
	for rows.Next() {
		var at struct{ id, host string }
		if err := rows.Scan(&at.id, &at.host); err != nil {
			return nil, fmt.Errorf("hold the sites at their addresses: scan: %w", err)
		}
		held[at] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("hold the sites at their addresses: %w", err)
	}
	return held, nil
}

// * GetSiteIngestDrops returns per-day drop counts for one site over the last
// * `days` site-local calendar days, most recent first.
// *
// * 🔑 THE SERVER OWNS THE TIMEZONE COMPUTATION. The caller passes a day count,
// * never a date range, and gets back days already resolved in the site's own
// * timezone with the resolved range echoed by the day labels themselves. A
// * client computing its own range would disagree with the dashboard the
// * customer is looking at, which is the whole reason the estate's rule is that
// * `period=` resolves server-side.
// *
// * `tz` is an IANA name from sites.timezone. An unknown name is an error, not
// * a silent fallback to UTC: silently shifting a support answer by hours is
// * worse than refusing to answer.
func (c *Client) GetSiteIngestDrops(ctx context.Context, siteID, tz string, days int) ([]SiteIngestDropDay, error) {
	if days <= 0 {
		return nil, fmt.Errorf("days must be positive, got %d", days)
	}
	if _, err := time.LoadLocation(tz); err != nil {
		return nil, fmt.Errorf("unknown site timezone %q: %w", tz, err)
	}

	ctx, cancel := withTimeout(ctx, MediumQueryTimeout)
	defer cancel()

	// * AT TIME ZONE converts the stored instant into the site's wall clock, and
	// * date_trunc then cuts the local day — so a day boundary is the customer's
	// * midnight, including across a DST transition, where a local day is 23 or
	// * 25 hours long. The window is anchored on the site's CURRENT day for the
	// * same reason presetZoneRange is.
	query := `
		SELECT
			to_char(date_trunc('day', bucket_hour AT TIME ZONE $2), 'YYYY-MM-DD') AS local_day,
			reason,
			SUM(drops)::bigint
		FROM site_ingest_drops
		WHERE site_id = $1
		  AND bucket_hour >= (
		        date_trunc('day', (now() AT TIME ZONE $2)) - make_interval(days => $3 - 1)
		      ) AT TIME ZONE $2
		GROUP BY local_day, reason
		ORDER BY local_day DESC, reason
	`
	rows, err := c.getDB().QueryContext(ctx, query, siteID, tz, days)
	if err != nil {
		return nil, fmt.Errorf("query site ingest drops: %w", err)
	}
	defer func() { _ = rows.Close() }()

	// * Preserve DESC day order while grouping, so the caller does not have to
	// * re-sort a map.
	//
	// 🔴 INITIALISED, NOT DECLARED — `[]T{}` and not `var out []T`. A Go nil
	// slice marshals to JSON `null`, not `[]`, so a site with no drops in range
	// used to answer `"buckets": null` and a consumer calling `.map()` on it
	// threw. Found in production on 28-08-2026, the day the endpoint shipped.
	//
	// ⚠️ The fix is HERE rather than in the handler, because this is where the
	// nil is created. A guard at the route boundary would leave every future
	// caller of this function holding the same nil, and the next one might not
	// remember to add one — which is how the same defect returns wearing
	// different clothes.
	//
	// 🔑 Empty and absent must not look the same on the wire. `total: 0` with
	// `buckets: []` says "we looked and there were none"; `null` says nothing at
	// all, and for a drop counter those are very different answers — the whole
	// reason this table exists is that `install_status` could not separate
	// "never installed" from "arriving and being refused".
	out := []SiteIngestDropDay{}
	index := map[string]int{}
	for rows.Next() {
		var day, reason string
		var n int64
		if err := rows.Scan(&day, &reason, &n); err != nil {
			return nil, fmt.Errorf("scan site ingest drops: %w", err)
		}
		i, seen := index[day]
		if !seen {
			out = append(out, SiteIngestDropDay{Day: day, Byreas: map[string]int64{}})
			i = len(out) - 1
			index[day] = i
		}
		out[i].Byreas[reason] = n
		out[i].Total += n
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate site ingest drops: %w", err)
	}
	return out, nil
}

// * DeleteExpiredIngestDropsBatch removes buckets strictly older than cutoff, in
// * batches, mirroring DeleteExpiredUptimeChecksBatch. Returns rows deleted.
func (c *Client) DeleteExpiredIngestDropsBatch(ctx context.Context, cutoff time.Time, batchSize int) (int64, error) {
	if batchSize <= 0 {
		return 0, fmt.Errorf("batchSize must be positive, got %d", batchSize)
	}

	var total int64
	for {
		ctx, cancel := withTimeout(ctx, BackgroundQueryTimeout)
		res, err := c.getDB().ExecContext(ctx, `
			DELETE FROM site_ingest_drops
			WHERE ctid IN (
				SELECT ctid FROM site_ingest_drops
				WHERE bucket_hour < $1
				LIMIT $2
			)
		`, cutoff, batchSize)
		cancel()
		if err != nil {
			return total, fmt.Errorf("delete expired ingest drops: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return total, fmt.Errorf("rows affected deleting ingest drops: %w", err)
		}
		total += n
		if n < int64(batchSize) {
			return total, nil
		}
	}
}
