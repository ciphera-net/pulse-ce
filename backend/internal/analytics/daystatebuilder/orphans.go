package daystatebuilder

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/lib/pq"

	"github.com/ciphera/pulse-backend/internal/analytics/chdeadline"
	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
)

// ─── The orphan-site collector ───────────────────────────────────────────────────────────────
//
// A site deleted from Postgres keeps its per-day state in ClickHouse forever unless something
// removes it, because every other cleanup path in this package starts from Postgres: retention
// (ListSiteRetentions), scheduling and re-homing (LoadSiteSchedulingInputs) and the collector's
// live-hour rule all enumerate `sites`, and a deleted site is simply not there. Four paths
// hard-delete a site — the soft-delete purge (internal/retention/soft_delete_purge.go purgeSite),
// PermanentDeleteSiteHandler, organization deletion (DeleteSitesByOrganizationID) and GDPR user
// erasure (DeleteOrphanSitesByUserID) — and none of them can reach ClickHouse: the Postgres DELETE
// of `events` reaches pulse.events as CDC tombstones, but no tombstone exists for state the
// builder derived. ds_dim / ds_path / ds_page / ds_campaign hold the site's referrers, paths,
// UTM values, countries and browsers per day, and (pulse-backend#1111) ds_visit holds one row per
// visit, so for an erased account the erasure was incomplete.
//
// This collector is path-independent: it does not hook any of the four deletions, it compares the
// two databases. Each pass (Loop.GCPass, when Config.OrphanGCEnabled):
//  1. ClickHouse FIRST: the distinct site_ids of every table in daystate.PhysicalTables() (both
//     tiers of every state table, plus ds_dirty). Every one is ordered by site_id first, so the
//     scan reads one sorted, well-compressed column (measured on production 10-10-2026, at
//     pulse_daystate's 4 threads: all 17 tables, 21.4 M rows, 600 KiB read from disk, 130 ms in
//     total, 1.8 MiB peak memory).
//  2. Postgres SECOND, and only for those ids: `SELECT id FROM sites WHERE id = ANY(...)`, a
//     primary-key lookup with NO deleted_at filter — a soft-deleted site keeps its state, so a
//     restore within the grace period finds its dashboard intact.
//  3. The guard (orphanSites): if ClickHouse holds two or more sites and Postgres knows none of
//     them, the pass refuses — that is a Postgres outage that returned no rows, or the wrong
//     database, never a real state of this estate.
//  4. Every table holding an orphan gets ONE synchronous mutation for all of that table's orphans.
//
// 🔴 The order of 1 and 2 is the race guard, and it is structural: the Postgres query is built
// from the ClickHouse result, so it cannot run first. A site must exist in Postgres before any of
// its state can exist in ClickHouse (the builder only builds sites it read from `sites`; pulse-cdc
// writes a ds_dirty marker only for an event, and an event row needs its site: production's
// events_site_id_fkey, ON DELETE CASCADE). So a site seen in ClickHouse at step 1 was in Postgres
// before step 2 ran — read from the primary (pulse-daystate's DATABASE_URL is postgres-main-rw) —
// and is missing at step 2 only if it was deleted. Reading Postgres first would let a site created
// between the two reads, whose first events reach ClickHouse within seconds, look deleted. A site
// deleted after step 2 is found on the next pass; so is one that gains state after step 1 (a
// build that raced its deletion).

// orphanPassTimeout bounds one orphan pass. A deletion is a synchronous mutation of the parts that
// hold the deleted sites' rows; the state tables are small (all 17 measured at about 3.7 GiB on
// production, 10-10-2026, mostly superseded settling generations), so minutes would already be
// extraordinary. Each statement carries its own limit (orphanDeleteMaxExecutionSeconds); this
// bounds the pass. A timeout leaves the mutation running in ClickHouse and the pass counted as
// failed; the next pass finds whatever is left (a second, identical mutation is harmless).
//
// 🔴 THIS DEADLINE NEVER REACHES THE DRIVER AS IT IS. clickhouse-go sends a context deadline as
// max_execution_time = remaining seconds + 5 with every statement, and the pulse_daystate profile
// refuses anything over 180 before the statement runs, so this 5-minute deadline (sent as about
// 304) made every pass fail at its first listing ("code: 452 … shouldn't be greater than 180",
// production from 10-10-2026 15:45 UTC until the fix). Every ClickHouse statement of the pass
// therefore takes its own context through chdeadline.Within(ctx, chdeadline.DaystateCeiling) —
// stateSiteIDs and deleteWithCount — which only ever shortens it: each statement gets at most 175 s
// of client wait, and the pass as a whole still ends here. CI holds it:
// TestOrphanPassRunsAsTheDaystateUser runs the pass under this deadline as a user carrying the
// production profile.
const orphanPassTimeout = 5 * time.Minute

// OrphanSweep is what one orphan pass did.
type OrphanSweep struct {
	// Sites is how many distinct sites the state tables held; Orphans how many of those Postgres no
	// longer has; Deleted how many orphans had their rows removed from every table that held them
	// this pass; Rows how many rows that removed.
	Sites, Orphans, Deleted int
	Rows                    uint64
}

// orphanSites returns the ClickHouse sites Postgres does not know, or refuses: when ClickHouse
// holds two or more sites and Postgres knows NONE of them, the Postgres read cannot be right (an
// outage that returned an empty set, a DATABASE_URL naming the wrong database). One unknown site
// alone is still deleted — a single-site environment whose site was deleted looks exactly like
// that, and a wrong database would show every site unknown, not one. The same shape as
// pulse-backend#1110's page_daily sweep (database.pageDailyCHOrphans), on purpose.
func orphanSites(chSites []string, known map[string]bool) ([]string, error) {
	var orphans []string
	for _, s := range chSites {
		if !known[s] {
			orphans = append(orphans, s)
		}
	}
	if len(chSites) >= 2 && len(orphans) == len(chSites) {
		return nil, fmt.Errorf("refusing to delete: Postgres knows none of the %d sites the state tables hold (is this the right database?)", len(chSites))
	}
	return orphans, nil
}

// stateSiteIDs returns the distinct site_ids table holds. Read through the lightweight-delete mask
// (the default): rows the settling collector already masked are not "held" — they are removed
// physically when their build-hour partition is dropped (gc.go), within hours.
func stateSiteIDs(ctx context.Context, ch *sql.DB, table string) ([]string, error) {
	ctx, cancel := chdeadline.Within(ctx, chdeadline.DaystateCeiling) // orphanPassTimeout's 🔴
	defer cancel()
	rows, err := ch.QueryContext(ctx, fmt.Sprintf(`SELECT DISTINCT toString(site_id) FROM %s`, table))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// existingSiteIDs returns which of ids exist in Postgres `sites`, soft-deleted rows INCLUDED (no
// deleted_at filter: see this file's header, step 2). pulse_daystate holds SELECT on sites
// (Infra workloads/postgres-main/pulse-daystate-grant.sql).
func existingSiteIDs(ctx context.Context, pg *sql.DB, ids []string) (map[string]bool, error) {
	rows, err := pg.QueryContext(ctx, `SELECT id::text FROM sites WHERE id = ANY($1::uuid[])`, pq.Array(ids))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	known := make(map[string]bool, len(ids))
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		known[id] = true
	}
	return known, rows.Err()
}

// orphanDeleteMaxExecutionSeconds is the time limit each orphan mutation statement asks for: the
// pulse_daystate profile's own ceiling (its <constraints> cap max_execution_time at 180; the
// profile default is 60, Infra workloads/clickhouse/clickhouse.yaml). A deletion is rare and may be
// large — an organization with many sites, or a site with 400 days of state in every month
// partition — so it gets the whole ceiling, not the default; the pass as a whole stays inside
// orphanPassTimeout. If a statement still runs out, ClickHouse keeps applying the mutation in the
// background and the pass is counted as failed; the next pass issues the same mutation, and since
// `site_id IN {array}` prunes by the primary key it finds little or nothing left to rewrite.
// This SETTINGS clause is the statement's server-side budget; the driver also sends one derived from
// the context, which deleteWithCount keeps at or under the same ceiling (orphanPassTimeout's 🔴), so
// the client stops waiting after at most 175 s while the server allows the statement 180.
const orphanDeleteMaxExecutionSeconds = 180

// orphanDeleteSQL is the erasure statement for table (DeleteOrphanSites' doc comment: a mutation,
// never a lightweight DELETE).
func orphanDeleteSQL(table string) string {
	return fmt.Sprintf(`ALTER TABLE %s DELETE WHERE %s SETTINGS mutations_sync = 1, max_execution_time = %d`,
		table, orphanWhere, orphanDeleteMaxExecutionSeconds)
}

// orphanWhere matches the rows of every site in {sites}. `site_id IN {array parameter}`, NOT
// `has({array}, site_id)`: measured on 25.8.33.6 (EXPLAIN indexes = 1, a 400 k-row table ordered
// by site_id) the IN form is a primary-key condition (3 of 46 granules read for one site) while
// has() is not analysed at all (46 of 46). Both work in a mutation.
const orphanWhere = `site_id IN {sites:Array(UUID)}`

// DeleteOrphanSites runs one orphan pass (this file's header). Every failure is counted in
// pulse_daystate_orphan_gc_failures_total by stage and returned; nothing is remembered between
// passes, so whatever a failed pass left is found again by the next one.
//
// 🔴 THE DELETE IS A MUTATION (`ALTER TABLE … DELETE … SETTINGS mutations_sync = 1`), NOT A
// LIGHTWEIGHT `DELETE FROM`, because this is an erasure: a lightweight delete only masks rows
// (`_row_exists`), and they stay on disk until their part is merged again, which for a settled
// month partition may be never. The mutation rewrites every part holding the sites' rows without
// them (the old parts go after old_parts_lifetime, 480 s on production), and mutations_sync makes
// the statement return only when that is done, so the next pass cannot find the same rows and
// queue a second mutation. Needs exactly `ALTER DELETE ON pulse.ds_*`, which pulse_daystate holds
// (read from system.grants on production 10-10-2026; the same grant PurgeSiteRetention uses). The
// mutation's own record (system.mutations) keeps the site UUIDs, never a row's content.
func DeleteOrphanSites(ctx context.Context, ch, pg *sql.DB) (res OrphanSweep, err error) {
	tables := daystate.PhysicalTables()
	held := make(map[string][]string, len(tables))
	seen := map[string]bool{}
	var chSites []string
	for _, table := range tables {
		ids, err := stateSiteIDs(ctx, ch, table)
		if err != nil {
			OrphanGCFailures.WithLabelValues("clickhouse").Inc()
			return res, fmt.Errorf("daystatebuilder: orphans: list sites in %s: %w", table, err)
		}
		held[table] = ids
		for _, id := range ids {
			if !seen[id] {
				seen[id] = true
				chSites = append(chSites, id)
			}
		}
	}
	res.Sites = len(chSites)
	if len(chSites) == 0 {
		return res, nil
	}

	known, err := existingSiteIDs(ctx, pg, chSites)
	if err != nil {
		OrphanGCFailures.WithLabelValues("postgres").Inc()
		return res, fmt.Errorf("daystatebuilder: orphans: read sites: %w", err)
	}
	orphans, err := orphanSites(chSites, known)
	if err != nil {
		OrphanGCFailures.WithLabelValues("guard").Inc()
		return res, fmt.Errorf("daystatebuilder: orphans: %w", err)
	}
	res.Orphans = len(orphans)
	if len(orphans) == 0 {
		return res, nil
	}
	isOrphan := make(map[string]bool, len(orphans))
	for _, id := range orphans {
		isOrphan[id] = true
	}

	unfinished := map[string]bool{}
	var errs []error
	for _, table := range tables {
		var sites []string
		for _, id := range held[table] {
			if isOrphan[id] {
				sites = append(sites, id)
			}
		}
		if len(sites) == 0 {
			continue
		}
		n, err := deleteWithCount(ctx, ch,
			fmt.Sprintf(`SELECT count() FROM %s WHERE %s`, table, orphanWhere),
			orphanDeleteSQL(table),
			chdriver.Named("sites", sites))
		if err != nil {
			OrphanGCFailures.WithLabelValues("clickhouse").Inc()
			errs = append(errs, fmt.Errorf("%s: %w", table, err))
			for _, id := range sites {
				unfinished[id] = true
			}
			continue
		}
		res.Rows += n
	}
	res.Deleted = len(orphans) - len(unfinished)
	RetentionDeletedRows.WithLabelValues("orphan").Add(float64(res.Rows))
	OrphanSitesDeleted.Add(float64(res.Deleted))
	if len(errs) > 0 {
		return res, fmt.Errorf("daystatebuilder: orphans: %d table deletions failed: %w", len(errs), errors.Join(errs...))
	}
	return res, nil
}
