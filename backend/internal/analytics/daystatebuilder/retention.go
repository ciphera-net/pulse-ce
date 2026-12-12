package daystatebuilder

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"

	"github.com/ciphera/pulse-backend/internal/analytics/chdeadline"
	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
)

// dataLogicalTables is every ds_* table (both tiers, via daystate.TableName) whose
// sorting key includes `generation` — schema.sql's own doc comment on why: these are an
// append-only history of every generation ever built, never collapsed by ReplacingMergeTree's
// own merge behaviour the way ds_meta is (ds_meta's sorting key is (site_id, day) only, so
// its own background merges — or a simple OPTIMIZE — naturally keep just the highest
// generation; these seven do not, because a rebuild can legitimately change WHICH keys
// exist for a day). ds_meta and ds_dirty are deliberately excluded here. ds_visit/ds_visitor_set
// (the Visitors surface, daystate/visit_sql.go) are per-PERSON rows. Inside the builder's backfill
// horizon they follow the Postgres retention purge by themselves (its DELETEs reach ClickHouse as
// tombstones with dirty markers, the day is rebuilt without them, the collector drops the old
// generation); a day older than the horizon is never rebuilt, so for a site whose retention is
// longer than the horizon only the purge below removes them (DAYSTATE_RETENTION_ENABLED). After the
// ingest cut the event deletion is a lightweight DELETE that writes dirty markers only for the
// boundary day (internal/eventstore), so this purge is then the only thing that removes older days'
// state.
var dataLogicalTables = []string{"ds_total", "ds_bucket", "ds_dim", "ds_path", "ds_page", "ds_campaign", "ds_goal", "ds_visit", "ds_visitor_set"}

// PurgeSiteRetention deletes every ds_* state row (both tiers, plus ds_dirty markers — nothing
// useful survives a purged day's markers either) for days before cutoffDay — design §4.5: "A daily
// job deletes, per site, … states older than the site's current data_retention_months". cutoffDay
// is the FIRST day still kept; everything strictly before it is deleted.
//
// 🔴 It deletes NO events (Phase 4 step 6, an internal note
// §4A.11). Until 11-10-2026 it also ran `ALTER TABLE pulse.events DELETE` for the same range, a
// second deletion path beside the one that owns events: Postgres retention (whose deletes pulse-cdc
// carries as tombstones) before the ingest cut, internal/eventstore's primitive after it, both in
// internal/retention and both preceded by the Postgres record (site_retention_state). Two paths
// deleting one table on two clocks (this one's AddDate months, that one's
// database.EventsRetentionCutoff hours) is how a reader ends up seeing a range one of them already
// removed; there is now exactly one.
//
// Synchronous (SETTINGS mutations_sync=1): a retention pass runs on its own schedule
// (Config.RetentionInterval, default daily), never on a request path, so waiting for the
// mutation to actually finish — rather than fire-and-forget — is the right tradeoff: the
// caller's own row-count return value would otherwise be a lie.
func PurgeSiteRetention(ctx context.Context, ch *sql.DB, siteID string, cutoffDay time.Time) (deletedState uint64, err error) {
	cutoffStart := time.Date(cutoffDay.Year(), cutoffDay.Month(), cutoffDay.Day(), 0, 0, 0, 0, time.UTC)

	for _, logical := range append([]string{"ds_meta"}, dataLogicalTables...) {
		for _, tier := range []daystate.Tier{daystate.Settled, daystate.Settling} {
			table := daystate.TableName(logical, tier)
			n, err := deleteWithCount(ctx, ch,
				fmt.Sprintf(`SELECT count(*) FROM %s WHERE site_id = {site_id:UUID} AND day < {cutoff:Date}`, table),
				fmt.Sprintf(`ALTER TABLE %s DELETE WHERE site_id = {site_id:UUID} AND day < {cutoff:Date} SETTINGS mutations_sync = 1`, table),
				chdriver.Named("site_id", siteID), chdriver.Named("cutoff", cutoffDay.Format("2006-01-02")))
			if err != nil {
				return deletedState, fmt.Errorf("daystatebuilder: purge %s for %s: %w", table, siteID, err)
			}
			deletedState += n
		}
	}

	n, err := deleteWithCount(ctx, ch,
		`SELECT count(*) FROM ds_dirty WHERE site_id = {site_id:UUID} AND bucket < {cutoff:DateTime('UTC')}`,
		`ALTER TABLE ds_dirty DELETE WHERE site_id = {site_id:UUID} AND bucket < {cutoff:DateTime('UTC')} SETTINGS mutations_sync = 1`,
		chdriver.Named("site_id", siteID), chdriver.Named("cutoff", cutoffStart))
	if err != nil {
		return deletedState, fmt.Errorf("daystatebuilder: purge ds_dirty for %s: %w", siteID, err)
	}
	deletedState += n

	RetentionDeletedRows.WithLabelValues("state").Add(float64(deletedState))
	return deletedState, nil
}

// gcSupersededGenerationsGrace is how long a (site, day)'s CURRENT generation must have been
// live in ds_meta before its SUPERSEDED generations become eligible for deletion from the data
// tables — review finding: a read in flight pins a (day, generation) pair once
// (chdash.GetDashboardDaystate, before its first merge query) and every merge statement trusts
// that pin for the rest of the request (merge.go's pinnedGenerations, closing a DIFFERENT
// generation-atomicity gap); nothing stopped this GC from deleting the exact generation a
// concurrent request had already pinned, which turns every one of that request's merge
// statements' INNER JOIN into a silent, indistinguishable-from-real zero. Any request that could
// still be pinning a SUPERSEDED generation must have read ds_meta BEFORE the generation that
// superseded it went live — so once that successor's own built_at is older than this grace
// window, no in-flight request can possibly still be holding the old pin (the window only needs
// to exceed the slowest plausible merge fan-out, measured in the design doc at well under a
// second; this is generous by two orders of magnitude on purpose, since GC is not
// latency-sensitive — RunRetention itself runs once a day). A (site, day) whose current
// generation is younger than this is simply skipped THIS pass; its superseded rows are still
// there, unread, and get swept on a later run once the condition holds.
const gcSupersededGenerationsGrace = 10 * time.Minute

// GCSupersededGenerations runs the settled tier's "daily lightweight DELETE of superseded
// generations" (design §4.5): any row in a data table (dataLogicalTables, settled
// physical copy) whose (site_id, day, generation) is not ds_meta's CURRENT pointer for
// that (site, day) is garbage — either an older generation a rebuild superseded, or (rare)
// leftovers from a crashed build that never reached its own ds_meta write (build.go's own
// doc comment on BuildChunk's idempotent-retry contract: such rows are "simply
// superseded", never read, by construction) — PROVIDED that current pointer has been live for
// at least gcSupersededGenerationsGrace (see its own doc comment: closes the pinned-generation
// GC race a review found, without the read path needing to re-validate anything).
func GCSupersededGenerations(ctx context.Context, ch *sql.DB) (deletedRows uint64, err error) {
	return GCSupersededGenerationsWithGrace(ctx, ch, gcSupersededGenerationsGrace)
}

// GCSupersededGenerationsWithGrace is GCSupersededGenerations with an injectable grace duration
// — exported so a test can use 0 (every current generation is "old enough") or an unreachably
// long one (nothing ever is) without waiting on a real clock. Production code always goes
// through GCSupersededGenerations, which fixes the grace at gcSupersededGenerationsGrace.
func GCSupersededGenerationsWithGrace(ctx context.Context, ch *sql.DB, grace time.Duration) (deletedRows uint64, err error) {
	graceSeconds := uint32(grace / time.Second)
	for _, logical := range dataLogicalTables {
		table := daystate.TableName(logical, daystate.Settled)
		current := `SELECT site_id, day, generation FROM ds_meta FINAL`
		currentOldEnough := fmt.Sprintf(
			`SELECT site_id, day FROM ds_meta FINAL WHERE built_at <= now64(6, 'UTC') - INTERVAL {grace_seconds:UInt32} SECOND`)
		where := fmt.Sprintf(`(site_id, day, generation) NOT IN (%s) AND (site_id, day) IN (%s)`, current, currentOldEnough)
		n, err := deleteWithCount(ctx, ch,
			fmt.Sprintf(`SELECT count(*) FROM %s t WHERE %s`, table, where),
			fmt.Sprintf(`ALTER TABLE %s DELETE WHERE %s SETTINGS mutations_sync = 1`, table, where),
			chdriver.Named("grace_seconds", graceSeconds))
		if err != nil {
			return deletedRows, fmt.Errorf("daystatebuilder: gc superseded generations in %s: %w", table, err)
		}
		deletedRows += n
	}
	RetentionDeletedRows.WithLabelValues("gc").Add(float64(deletedRows))
	return deletedRows, nil
}

// GCSettlingPartitions drops every settling-tier hour partition that holds no LIVE
// generation — design §4.5's "their tables are partitioned by the hour the build ran, so
// a scheduler can drop a whole superseded partition cheaply instead of deleting rows one
// at a time". A generation's rows all share the SAME built_at/built_at_part value (every
// insert in one BuildChunk call binds the one `builtAt` computed at its start — build.go),
// so the live set is exactly the distinct build-hours still named by a CURRENT
// ds_meta_settling row; every other partition physically present belongs to a superseded
// generation and nothing in the settling tier ever reads it (merge.go only ever joins a
// data table to ds_meta's current generation).
func GCSettlingPartitions(ctx context.Context, ch *sql.DB) (droppedPartitions int, err error) {
	liveHours, err := liveSettlingHours(ctx, ch)
	if err != nil {
		return 0, err
	}
	for _, logical := range append([]string{"ds_meta"}, dataLogicalTables...) {
		table := daystate.TableName(logical, daystate.Settling)
		partitions, err := tablePartitions(ctx, ch, table)
		if err != nil {
			return droppedPartitions, fmt.Errorf("daystatebuilder: list partitions of %s: %w", table, err)
		}
		for _, p := range partitions {
			if liveHours[p] {
				continue
			}
			if _, err := ch.ExecContext(ctx, fmt.Sprintf("ALTER TABLE %s DROP PARTITION '%s'", table, p)); err != nil {
				return droppedPartitions, fmt.Errorf("daystatebuilder: drop partition %s on %s: %w", p, table, err)
			}
			droppedPartitions++
		}
	}
	return droppedPartitions, nil
}

// liveSettlingHours returns the set of build-hour partition ids (as system.parts'
// own `partition` string, via partitionIDFor) that ds_meta_settling's CURRENT (FINAL)
// rows still point at — the partitions GCSettlingPartitions must never drop.
func liveSettlingHours(ctx context.Context, ch *sql.DB) (map[string]bool, error) {
	rows, err := ch.QueryContext(ctx, `SELECT DISTINCT built_at FROM ds_meta_settling FINAL`)
	if err != nil {
		return nil, fmt.Errorf("daystatebuilder: live settling hours: %w", err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var builtAt time.Time
		if err := rows.Scan(&builtAt); err != nil {
			return nil, fmt.Errorf("daystatebuilder: live settling hours: scan: %w", err)
		}
		out[partitionIDFor(builtAt)] = true
	}
	return out, rows.Err()
}

// tablePartitions returns table's distinct active-part partition ids from system.parts.
func tablePartitions(ctx context.Context, ch *sql.DB, table string) ([]string, error) {
	rows, err := ch.QueryContext(ctx, `
		SELECT DISTINCT partition FROM system.parts
		WHERE database = currentDatabase() AND table = {table:String} AND active`,
		chdriver.Named("table", table))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// partitionIDFor renders builtAt's toStartOfHour(...) partition exactly as
// system.parts.partition prints it for this schema's PARTITION BY toStartOfHour(<col>)
// tables — ClickHouse 25.8 prints a single-DateTime partition key as the formatted
// 'YYYY-MM-DD HH:MM:SS' value with no surrounding tuple syntax (verified directly against
// ds966-clickhouse in retention_test.go's TestGCSettlingPartitionsPartitionIDFormat; if a
// future ClickHouse version changes this rendering, that test fails first).
func partitionIDFor(builtAt time.Time) string {
	return builtAt.UTC().Truncate(time.Hour).Format("2006-01-02 15:04:05")
}

// deleteWithCount counts matching rows (indexed by the same site_id-prefixed ORDER BY
// every table in this schema starts with, so the count itself is cheap), then runs the
// synchronous mutation, returning the count it measured BEFORE deleting — the mutation's
// own result carries no row count, and counting after would just read zero.
//
// Each of the two statements runs under chdeadline.Within(ctx, chdeadline.DaystateCeiling): the
// orphan pass calls this under a 5-minute deadline, which clickhouse-go would otherwise send as
// max_execution_time ≈ 304 and the pulse_daystate profile refuse (orphanPassTimeout's 🔴). The
// retention purge and the settled-tier collector call it with no deadline today, which Within leaves
// untouched; clamped here, a deadline a caller adds later cannot break them the same way.
func deleteWithCount(ctx context.Context, ch *sql.DB, countSQL, deleteSQL string, args ...any) (uint64, error) {
	var n uint64
	countCtx, cancelCount := chdeadline.Within(ctx, chdeadline.DaystateCeiling)
	err := ch.QueryRowContext(countCtx, countSQL, args...).Scan(&n)
	cancelCount()
	if err != nil {
		return 0, fmt.Errorf("count: %w", err)
	}
	if n == 0 {
		return 0, nil
	}
	deleteCtx, cancelDelete := chdeadline.Within(ctx, chdeadline.DaystateCeiling)
	defer cancelDelete()
	if _, err := ch.ExecContext(deleteCtx, deleteSQL, args...); err != nil {
		return 0, fmt.Errorf("delete: %w", err)
	}
	return n, nil
}

// SiteRetention is one site's retention policy, read fresh from Postgres on every
// retention pass (never cached — a site's own retention change must take effect on the
// very next run, the same "server is the source of truth" discipline every other
// retention-shaped job in this codebase already follows).
type SiteRetention struct {
	SiteID              string
	DataRetentionMonths int
}

// ListSiteRetentions returns every site with a non-zero data_retention_months
// (0 = keep forever, so there is nothing for the purge half of RunRetention to do for
// it), reproduced here with a bare *sql.DB so this package does not need to depend on
// internal/database for one query. Since 06-11-2026 a site keeps its team's plan's
// retention and the column is the server's mirror of it (database.SyncSiteRetentionMirror),
// read here because pulse_daystate cannot read organization_billing.
func ListSiteRetentions(ctx context.Context, pg *sql.DB) ([]SiteRetention, error) {
	rows, err := pg.QueryContext(ctx, `
		SELECT id, data_retention_months FROM sites WHERE data_retention_months > 0 AND deleted_at IS NULL`)
	if err != nil {
		return nil, fmt.Errorf("daystatebuilder: list site retentions: %w", err)
	}
	defer rows.Close()
	var out []SiteRetention
	for rows.Next() {
		var s SiteRetention
		if err := rows.Scan(&s.SiteID, &s.DataRetentionMonths); err != nil {
			return nil, fmt.Errorf("daystatebuilder: list site retentions: scan: %w", err)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// RunRetention is §4.5's per-site age purge (the superseded-generation GC moved to the
// collector, gc.go). Errors from one site's purge do not stop the
// others — each is logged by the caller and the pass continues, because one site's bad
// data should never block retention for the rest of the estate.
func RunRetention(ctx context.Context, ch, pg *sql.DB, now time.Time, onSiteError func(siteID string, err error)) error {
	sites, err := ListSiteRetentions(ctx, pg)
	if err != nil {
		return err
	}
	for _, s := range sites {
		cutoff := now.AddDate(0, -s.DataRetentionMonths, 0)
		if _, err := PurgeSiteRetention(ctx, ch, s.SiteID, cutoff); err != nil {
			if onSiteError != nil {
				onSiteError(s.SiteID, err)
			}
		}
	}
	// The superseded-generation GC is no longer part of this pass: the collector (gc.go) runs
	// it on its own interval, independent of DAYSTATE_RETENTION_ENABLED, with a grace rule
	// GCSettlingPartitions alone does not have (PULSE-296).
	return nil
}
