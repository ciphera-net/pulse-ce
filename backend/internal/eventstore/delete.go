package eventstore

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"

	"github.com/ciphera/pulse-backend/internal/analytics/chdeadline"
)

// defaultMarkerSkew is added to a dirty marker's lsn. After the cut the per-day state builder builds a
// day at the ingest watermark (min acked_through over the ingest pods, a nanosecond clock reading) and
// treats the day as stale while a marker's lsn exceeds it. A marker written after an acknowledged
// rewrite or delete, stamped with this pod's clock, is sound as long as no ingest pod's clock runs
// ahead of this one by more than the skew: a build that started before the change landed read a
// watermark below the marker and rebuilds. NTP keeps the pods within milliseconds; a second costs the
// day at most a second of extra staleness.
const defaultMarkerSkew = time.Second

// markDirty writes one ds_dirty marker per bucket, AFTER the change it describes was acknowledged
// (§4A.11: a marker written before could be consumed by a build that ran before the change landed).
func (s *Store) markDirty(ctx context.Context, siteID string, buckets []time.Time) error {
	if len(buckets) == 0 {
		return nil
	}
	lsn := uint64(s.now().Add(s.markerSkew).UnixNano())
	ctx, cancel := chdeadline.Within(ctx, chdeadline.WriterCeiling)
	defer cancel()
	batch, err := s.conn.PrepareBatch(ctx, "INSERT INTO ds_dirty (site_id, bucket, lsn)")
	if err != nil {
		return fmt.Errorf("eventstore: prepare dirty markers: %w", err)
	}
	defer batch.Close()
	for _, b := range buckets {
		if err := batch.Append(siteID, b, lsn); err != nil {
			return fmt.Errorf("eventstore: append dirty marker: %w", err)
		}
	}
	if err := batch.Send(); err != nil {
		return fmt.Errorf("eventstore: write dirty markers: %w", err)
	}
	return nil
}

func (s *Store) bucketsOf(ctx context.Context, query string, args ...any) ([]time.Time, error) {
	var out []time.Time
	if err := s.query(ctx, func(rows chdriver.Rows) error {
		var b time.Time
		if err := rows.Scan(&b); err != nil {
			return err
		}
		out = append(out, b)
		return nil
	}, query, args...); err != nil {
		return nil, fmt.Errorf("eventstore: read buckets: %w", err)
	}
	return out, nil
}

// lightweightDelete is the deletion primitive's one statement shape: a lightweight DELETE that
// returns only once the mask is applied (lightweight_deletes_sync = 2), so a caller that records
// completion afterwards records something true. It masks every version of every matching row
// (site_id and timestamp are in the sorting key, so all versions of a row match together); FINAL
// then never sees them. The rows stay on disk until a merge rewrites their part (the nightly
// OPTIMIZE of closed partitions, §4A.2) or APPLY DELETED MASK.
const lightweightDeleteSettings = ` SETTINGS lightweight_deletes_sync = 2`

// DeleteSiteEventsBefore is retention: every row of siteID with timestamp < before. The caller has
// recorded `before` in Postgres first (database.RecordEventsPurgedBefore), so a crash between the
// record and this call is repaired by the next pass; the delete runs under `lock`, so no page-rule
// rewrite can re-insert a row it masks.
//
// The count comes first and a zero count sends nothing (the same pattern as the day-state purge):
// a DELETE on this server is a mutation over every part of the partitions it touches even when no
// row matches. The count is of physical row versions, tombstones included, not of events.
//
// The site-local day holding `before` loses only part of its rows, so its per-day state must be
// rebuilt as it is today when CDC's tombstones dirty-mark it: the 15-minute buckets of the deleted
// rows in the last 24 hours before `before` are marked after the delete. Older days are outside the
// builder's range for this site (it never builds before the retention cutoff).
func (s *Store) DeleteSiteEventsBefore(ctx context.Context, siteID string, before time.Time, lock SiteLock) (n uint64, err error) {
	err = lock.run(ctx, func(ctx context.Context) error {
		n, err = s.deleteSiteEventsBefore(ctx, siteID, before)
		return err
	})
	return n, err
}

func (s *Store) deleteSiteEventsBefore(ctx context.Context, siteID string, before time.Time) (uint64, error) {
	args := []any{clickhouse.Named("site_id", siteID), clickhouse.Named("before", before.UTC())}
	var n uint64
	if err := s.queryRow(ctx, []any{&n}, `
		-- cerberus-visibility-exempt: DELETER. Counts the row versions retention is about to delete, whatever their verdict.
		SELECT count() FROM pulse.events WHERE site_id = {site_id:UUID} AND timestamp < {before:DateTime64(6, 'UTC')}`,
		args...); err != nil {
		return 0, fmt.Errorf("eventstore: count %s before %s: %w", siteID, before.Format(time.RFC3339), err)
	}
	if n == 0 {
		// The engagement table's rows of the range go too, even when the events are already gone (a
		// pass that deleted the events and died before reaching it).
		if _, err := s.deleteEngagementWhere(ctx, "site_id = {site_id:UUID} AND event_ts < {before:DateTime64(6, 'UTC')}", args...); err != nil {
			return 0, err
		}
		return 0, nil
	}
	buckets, err := s.bucketsOf(ctx, `
		-- cerberus-visibility-exempt: DELETER. The buckets of the boundary day's rows retention is about to delete.
		SELECT DISTINCT toStartOfFifteenMinutes(timestamp) FROM pulse.events
		WHERE site_id = {site_id:UUID} AND timestamp >= {from:DateTime64(6, 'UTC')} AND timestamp < {before:DateTime64(6, 'UTC')}`,
		append(args, clickhouse.Named("from", before.UTC().Add(-24*time.Hour)))...)
	if err != nil {
		return 0, err
	}
	if err := s.exec(ctx, `
		-- cerberus-visibility-exempt: DELETER. Retention removes rows rather than counting them.
		DELETE FROM pulse.events WHERE site_id = {site_id:UUID} AND timestamp < {before:DateTime64(6, 'UTC')}`+lightweightDeleteSettings,
		args...); err != nil {
		return 0, fmt.Errorf("eventstore: delete %s before %s: %w", siteID, before.Format(time.RFC3339), err)
	}
	// 🔑 Cut gate 7 (§4A.11, §4A.14): retention covers pulse.event_engagement too. Its rows are keyed
	// by their event's own timestamp (event_ts), so the same cutoff removes exactly the measures of
	// the events just deleted; readers reach engagement only through its event, so nothing a reader
	// sees changes, and this is the erasure the retention promise makes.
	if _, err := s.deleteEngagementWhere(ctx, "site_id = {site_id:UUID} AND event_ts < {before:DateTime64(6, 'UTC')}", args...); err != nil {
		return n, err
	}
	if err := s.markDirty(ctx, siteID, buckets); err != nil {
		return n, err
	}
	return n, nil
}

// DeleteSiteEvents deletes every row of a site that no longer exists in Postgres (a hard delete, the
// soft-delete purge, an organisation or account delete, or an orphan the sweep found), with its
// engagement and its holds. No dirty markers: the per-day state of a deleted site is removed whole by
// its own orphan pass (daystatebuilder's orphan GC), which reads the same Postgres `sites`.
func (s *Store) DeleteSiteEvents(ctx context.Context, siteID string, lock SiteLock) (n uint64, err error) {
	err = lock.run(ctx, func(ctx context.Context) error {
		n, err = s.deleteSiteEvents(ctx, siteID)
		return err
	})
	return n, err
}

func (s *Store) deleteSiteEvents(ctx context.Context, siteID string) (uint64, error) {
	args := []any{clickhouse.Named("site_id", siteID)}
	var n uint64
	if err := s.queryRow(ctx, []any{&n}, `
		-- cerberus-visibility-exempt: DELETER. Counts the row versions of a deleted site, whatever their verdict.
		SELECT count() FROM pulse.events WHERE site_id = {site_id:UUID}`, args...); err != nil {
		return 0, fmt.Errorf("eventstore: count %s: %w", siteID, err)
	}
	if n > 0 {
		if err := s.exec(ctx, `
			-- cerberus-visibility-exempt: DELETER. A deleted site's rows are removed, not counted.
			DELETE FROM pulse.events WHERE site_id = {site_id:UUID}`+lightweightDeleteSettings, args...); err != nil {
			return 0, fmt.Errorf("eventstore: delete %s: %w", siteID, err)
		}
	}
	// Cut gate 7: a deleted site's engagement goes with its events (and is swept even when the events
	// were already gone).
	if _, err := s.deleteEngagementWhere(ctx, "site_id = {site_id:UUID}", args...); err != nil {
		return n, err
	}
	// And its holds, every writer's (holds.go): the bot filter's exist only in ClickHouse.
	if _, err := s.deleteSiteHolds(ctx, siteID); err != nil {
		return n, err
	}
	return n, nil
}

// deleteEngagementWhere is the deletion primitive on pulse.event_engagement (EngagementTable): count
// first, a lightweight DELETE only when something matches. An absent table (UNKNOWN_TABLE: before
// the engagement lane ever ran) has nothing to delete; any other error, an ACCESS_DENIED for a
// missing grant included, fails the deletion so it is retried, never skipped.
func (s *Store) deleteEngagementWhere(ctx context.Context, where string, args ...any) (uint64, error) {
	var n uint64
	if err := s.queryRow(ctx, []any{&n}, `
		-- cerberus-visibility-exempt: DELETER. Counts the engagement rows a deletion is about to remove, whatever their verdict.
		SELECT count() FROM `+EngagementTable+` WHERE `+where, args...); err != nil {
		var ex *clickhouse.Exception
		if errors.As(err, &ex) && ex.Code == errUnknownTable {
			return 0, nil
		}
		return 0, fmt.Errorf("eventstore: count %s: %w", EngagementTable, err)
	}
	if n == 0 {
		return 0, nil
	}
	if err := s.exec(ctx, `
		-- cerberus-visibility-exempt: DELETER. Engagement rows are removed with their events.
		DELETE FROM `+EngagementTable+` WHERE `+where+lightweightDeleteSettings, args...); err != nil {
		return 0, fmt.Errorf("eventstore: delete from %s: %w", EngagementTable, err)
	}
	return n, nil
}

// SiteIDs lists every site with at least one row in pulse.events — the orphan sweep's input. It reads
// only the first column of the sorting key.
func (s *Store) SiteIDs(ctx context.Context) ([]string, error) {
	var out []string
	if err := s.query(ctx, func(rows chdriver.Rows) error {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		out = append(out, id)
		return nil
	}, `
		-- cerberus-visibility-exempt: DELETER. The orphan sweep lists every site with stored rows, whatever their verdict.
		SELECT DISTINCT toString(site_id) FROM pulse.events`); err != nil {
		return nil, fmt.Errorf("eventstore: list sites: %w", err)
	}
	// Cut gate 7: a site whose events are gone but whose engagement rows are not (deleted before this
	// coverage existed) is an orphan too.
	seen := make(map[string]bool, len(out))
	for _, id := range out {
		seen[id] = true
	}
	if err := s.query(ctx, func(rows chdriver.Rows) error {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
		return nil
	}, `
		-- cerberus-visibility-exempt: DELETER. The orphan sweep lists every site with stored engagement, whatever its verdict.
		SELECT DISTINCT toString(site_id) FROM `+EngagementTable); err != nil {
		var ex *clickhouse.Exception
		if !errors.As(err, &ex) || ex.Code != errUnknownTable {
			return nil, fmt.Errorf("eventstore: list engagement sites: %w", err)
		}
	}
	return out, nil
}
