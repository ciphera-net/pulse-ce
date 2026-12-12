package eventstore

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
)

// The ClickHouse statements of a site reset once ClickHouse is the system of record (Phase 4 cut gate
// 2, an internal note §4A.13). internal/sitereset runs them in order,
// under the site's events lock, against a Postgres record written first (event_deletions, migration
// 241); this file holds only the statements.
//
// A reset differs from the whole-site deletion (delete.go) in one way: the site keeps collecting, so
// the events go UP TO AN INSTANT (versionThrough, the reset's _version bound), and the per-day state
// the builder derived from them goes in two steps, pointers first, rows later (sitereset's doc).

// StateTables names the per-day state tables a reset deletes from: Pointers are ds_meta in both tiers
// (the one table a reader consults to find a day's state), Data every other tiered ds_* table in both
// tiers. internal/sitereset passes internal/analytics/daystate's registry, so this package stays free
// of internal/database. ds_dirty is in neither: its markers carry no data, and a reset leaves the
// markers that events accepted after it are writing.
type StateTables struct {
	Pointers, Data []string
}

var stateTableName = regexp.MustCompile(`^ds_[a-z_]+$`)

func (t StateTables) check() error {
	if len(t.Pointers) == 0 || len(t.Data) == 0 {
		return fmt.Errorf("eventstore: state tables: pointers %d, data %d; want both", len(t.Pointers), len(t.Data))
	}
	for _, n := range append(append([]string(nil), t.Pointers...), t.Data...) {
		if !stateTableName.MatchString(n) {
			return fmt.Errorf("eventstore: %q is not a per-day state table", n)
		}
	}
	return nil
}

// stateMutationSettings: the state deletions are mutations, not lightweight deletes (an erasure:
// ds_visit holds one row per visit, and a masked row stays on disk until its part merges again, which
// for a settled month may be never — the orphan collector's reasoning, daystatebuilder/orphans.go),
// and the statement returns only once the mutation is done.
const stateMutationSettings = ` SETTINGS mutations_sync = 1`

// SiteStateFence returns the highest generation any per-day state row of the site carries, pointer or
// data, either tier (0: none). Read under the lock before the pointers go: with every build running
// under the same lock in shared mode (database.WithSiteEventsLockShared), no build is in flight, so
// every state row that exists then — a crashed build's leftovers included — is at or below it, and
// every build after the reset mints a newer generation (daystate.NewGeneration is the builder's clock in
// microseconds, later by at least the reset's own duration).
func (s *Store) SiteStateFence(ctx context.Context, siteID string, t StateTables, lock SiteLock) (fence uint64, err error) {
	if err := t.check(); err != nil {
		return 0, err
	}
	parts := make([]string, 0, len(t.Pointers)+len(t.Data))
	for _, n := range append(append([]string(nil), t.Pointers...), t.Data...) {
		parts = append(parts, `SELECT max(generation) AS g FROM `+n+` WHERE site_id = {site_id:UUID}`)
	}
	err = lock.run(ctx, func(ctx context.Context) error {
		return s.queryRow(ctx, []any{&fence}, `SELECT max(g) FROM (`+strings.Join(parts, ` UNION ALL `)+`)`,
			clickhouse.Named("site_id", siteID))
	})
	if err != nil {
		return 0, fmt.Errorf("eventstore: state fence of %s: %w", siteID, err)
	}
	return fence, nil
}

// DeleteSiteStatePointers deletes every per-day state pointer of the site (ds_meta, both tiers). From
// the moment a day has no pointer, no reader serves it from state: chdash.DayStateMeta finds no row, the
// day is ineligible and the whole request takes the raw path over pulse.events (and a builder sweep
// sees it as never built). Count first; a table with nothing of the site's gets no mutation.
func (s *Store) DeleteSiteStatePointers(ctx context.Context, siteID string, t StateTables, lock SiteLock) (n uint64, err error) {
	if err := t.check(); err != nil {
		return 0, err
	}
	err = lock.run(ctx, func(ctx context.Context) error {
		for _, table := range t.Pointers {
			k, err := s.deleteCounted(ctx, table, `site_id = {site_id:UUID}`, clickhouse.Named("site_id", siteID))
			if err != nil {
				return err
			}
			n += k
		}
		return nil
	})
	return n, err
}

// DeleteSiteStateThrough deletes the site's per-day state data rows that no pointer names and whose
// generation is at or below fence (SiteStateFence's value). The pointers went in the reset's first
// phase, so every pre-reset row qualifies; a build after the reset wrote a newer generation and a
// pointer to it, so its rows are kept twice over. A grace period after the pointers went comes first
// (internal/sitereset): a reader that pinned a generation before then has finished with it.
func (s *Store) DeleteSiteStateThrough(ctx context.Context, siteID string, fence uint64, t StateTables, lock SiteLock) (n uint64, err error) {
	if err := t.check(); err != nil {
		return 0, err
	}
	named := make([]string, 0, len(t.Pointers))
	for _, p := range t.Pointers {
		named = append(named, `SELECT day, generation FROM `+p+` FINAL WHERE site_id = {site_id:UUID}`)
	}
	where := `site_id = {site_id:UUID} AND generation <= {fence:UInt64} AND (day, generation) NOT IN (` +
		strings.Join(named, ` UNION ALL `) + `)`
	err = lock.run(ctx, func(ctx context.Context) error {
		for _, table := range t.Data {
			k, err := s.deleteCounted(ctx, table, where, clickhouse.Named("site_id", siteID), clickhouse.Named("fence", fence))
			if err != nil {
				return err
			}
			n += k
		}
		return nil
	})
	return n, err
}

func (s *Store) deleteCounted(ctx context.Context, table, where string, args ...any) (uint64, error) {
	var n uint64
	if err := s.queryRow(ctx, []any{&n}, `SELECT count() FROM `+table+` WHERE `+where, args...); err != nil {
		return 0, fmt.Errorf("eventstore: count %s: %w", table, err)
	}
	if n == 0 {
		return 0, nil
	}
	if err := s.exec(ctx, `ALTER TABLE `+table+` DELETE WHERE `+where+stateMutationSettings, args...); err != nil {
		return 0, fmt.Errorf("eventstore: delete from %s: %w", table, err)
	}
	return n, nil
}

// DeleteSiteEventsThrough is the reset's events statement: every row of the site with
// _version <= versionThrough, through the deletion primitive's one statement shape (a lightweight
// DELETE that returns once the mask is applied, count first, delete.go). An event accepted after the
// reset carries a higher version (its batch's flush instant) and stays. Every version of a row at or
// below the bound is masked; a row rewritten after the reset (a version above it) can only have been
// read from a post-reset row, because every rewrite window holds the same lock and finishes a pending
// reset's first phase before it reads (internal/reprocess).
//
// No dirty markers: the reset deleted the site's per-day state pointers first, so every day of the site
// is unbuilt, served raw, and built afresh by the builder.
func (s *Store) DeleteSiteEventsThrough(ctx context.Context, siteID string, versionThrough uint64, lock SiteLock) (n uint64, err error) {
	err = lock.run(ctx, func(ctx context.Context) error {
		args := []any{clickhouse.Named("site_id", siteID), clickhouse.Named("through", versionThrough)}
		if err := s.queryRow(ctx, []any{&n}, `
			-- cerberus-visibility-exempt: DELETER. Counts the row versions a site reset is about to delete, whatever their verdict.
			SELECT count() FROM pulse.events WHERE site_id = {site_id:UUID} AND _version <= {through:UInt64}`,
			args...); err != nil {
			return fmt.Errorf("eventstore: count %s through %d: %w", siteID, versionThrough, err)
		}
		if n == 0 {
			return nil
		}
		if err := s.exec(ctx, `
			-- cerberus-visibility-exempt: DELETER. A site reset removes rows rather than counting them.
			DELETE FROM pulse.events WHERE site_id = {site_id:UUID} AND _version <= {through:UInt64}`+lightweightDeleteSettings,
			args...); err != nil {
			return fmt.Errorf("eventstore: delete %s through %d: %w", siteID, versionThrough, err)
		}
		return nil
	})
	return n, err
}

// EngagementTable is pulse.event_engagement, the insert-only engagement table of Phase 4 step 4
// (pulse-backend#1141, §4A.4): one row per engagement flush per event, keyed by the event's own
// (site_id, timestamp, id) as (site_id, event_ts, event_id). A var only so a test can name a table that
// does not exist.
var EngagementTable = "pulse.event_engagement"

// DeleteSiteEngagementThrough deletes the engagement rows of the site's events that a reset deleted:
// rows with event_ts at or before the reset (the bound read as an instant) whose event no longer
// exists. An event accepted before the reset but flushed after it is kept by DeleteSiteEventsThrough,
// and its engagement is kept here with it. Readers reach engagement only through its event (a join from
// pulse.events FINAL), so the rows are unreachable from the moment their events go; this is the erasure,
// and phase 2 runs it, once every event accepted before the reset has landed.
//
// present is false when the table does not exist (UNKNOWN_TABLE): before #1141 there is nothing to
// delete. Any other failure, an ACCESS_DENIED for a missing grant included, is an error: a reset never
// skips a table it could not read.
//
// A lightweight DELETE like the events' (the table is as large as pulse.events and ordered by site_id
// first, so a mutation would rewrite every part in range): it needs SELECT, ALTER UPDATE and ALTER
// DELETE on the table for the write identity (cut gate 1).
func (s *Store) DeleteSiteEngagementThrough(ctx context.Context, siteID string, versionThrough uint64, lock SiteLock) (n uint64, present bool, err error) {
	resetAt := time.Unix(0, int64(versionThrough)).UTC()
	where := `site_id = {site_id:UUID} AND event_ts <= {reset_at:DateTime64(6, 'UTC')}
		AND (event_ts, event_id) NOT IN (
			SELECT timestamp, id FROM pulse.events WHERE site_id = {site_id:UUID} AND timestamp <= {reset_at:DateTime64(6, 'UTC')})`
	args := []any{clickhouse.Named("site_id", siteID), clickhouse.Named("reset_at", resetAt)}
	err = lock.run(ctx, func(ctx context.Context) error {
		if err := s.queryRow(ctx, []any{&n}, `
			-- cerberus-visibility-exempt: DELETER. Counts the engagement rows of the events a site reset deleted, whatever their verdict.
			SELECT count() FROM `+EngagementTable+` WHERE `+where, args...); err != nil {
			var ex *clickhouse.Exception
			if errors.As(err, &ex) && ex.Code == errUnknownTable {
				return errTableAbsent
			}
			return fmt.Errorf("eventstore: count %s engagement of %s: %w", EngagementTable, siteID, err)
		}
		present = true
		if n == 0 {
			return nil
		}
		if err := s.exec(ctx, `
			-- cerberus-visibility-exempt: DELETER. A site reset removes the engagement of the events it deleted.
			DELETE FROM `+EngagementTable+` WHERE `+where+lightweightDeleteSettings, args...); err != nil {
			return fmt.Errorf("eventstore: delete %s engagement of %s: %w", EngagementTable, siteID, err)
		}
		return nil
	})
	if errors.Is(err, errTableAbsent) {
		return 0, false, nil
	}
	return n, present, err
}

// errUnknownTable is ClickHouse's UNKNOWN_TABLE.
const errUnknownTable = 60

var errTableAbsent = errors.New("eventstore: table absent")
