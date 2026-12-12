package daystatebuilder

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"sort"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"

	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
)

// ─── The superseded-generation collector (PULSE-296) ─────────────────────────────────────────
//
// Every data table keeps every generation side by side (generation is part of the sorting key,
// so a pinned generation can never vanish mid-read — tables.go), and a viewed site's open day is
// rebuilt every OpenDayDebounce (~33 s). Something therefore has to remove superseded
// generations, or the settling tier grows without bound (measured 05-10-2026: ~0.7 GiB/h, 654
// generations of one open day by 13:57 UTC). The removal code existed (retention.go:
// GCSettlingPartitions, GCSupersededGenerations) but ran only inside RunRetention, which
// DAYSTATE_RETENTION_ENABLED gates off because the same pass also deletes mirror rows. This
// collector runs on its own interval (Config.GCInterval), independent of that flag.
//
// One pass (Loop.gcPass):
//  1. ReadSettlingSnapshot: ClickHouse's clock, then every (site, day) whose CURRENT generation —
//     the newest across BOTH tiers, the rule chdash.DayStateMeta and FetchDayStatuses also apply —
//     is in the settling tier. Each one's build hour is live (liveHours), unless its site no
//     longer exists (nothing reads a deleted site's state).
//  2. Settling partitions (PARTITION BY toStartOfHour(built_at_part)) are dropped when
//     settlingPartitionDroppable holds against BOTH this snapshot and the previous pass's.
//  3. The settled tier's superseded rows (PARTITION BY month, so rows, not partitions) go through
//     GCSupersededGenerations, which has its own grace.
//  4. Re-home: a live settling generation older than Config.RehomeAge is rebuilt, so one quiet
//     (site, day) — an open day nobody views any more, a closed day no late event touches — stops
//     pinning an old hour partition full of OTHER sites' superseded generations (measured: 12
//     unviewed sites' open days kept the whole 09:00 partition alive at 14:05).
//  5. Orphans (orphans.go, Config.OrphanGCEnabled): every row, in every tier, of a site that no
//     longer exists in Postgres. Steps 1-4 only ever look at sites Postgres lists, so without this
//     a deleted site's state is never removed by anything.
//
// 🔴 Grace. A read pins its (day, generation) pairs once, before its first merge, and every
// merge is bounded by the dashboard timeout (30 s). A partition is dropped only when it held no
// live generation in the PREVIOUS pass (≥ GCInterval ago) AND now, and its hour ended at least
// settlingGCMargin before the previous pass's clock. A past hour can only go from live to
// non-live (no build stamps a past hour), so non-live at the previous pass means non-live for at
// least one GCInterval: no read in flight can still be pinning anything in it. The margin also
// covers a build that started in that hour and is still writing (its data rows land before its
// ds_meta row) and a builder clock running behind ClickHouse's.

// settlingGCMargin: a partition's hour must have ended this long before the previous pass.
const settlingGCMargin = 15 * time.Minute

// maxRehomePerPass bounds the days one collector pass may rebuild (oldest first), so a backlog
// after an outage cannot hold the builder away from its own sweep for long.
const maxRehomePerPass = 24

// LivePin is one (site, day) whose current generation is in the settling tier.
type LivePin struct {
	SiteID     string
	Day        time.Time // the stored Date: UTC midnight of the site-local calendar day
	BuiltAt    time.Time
	Generation uint64
}

// SettlingSnapshot is one collector pass's view of what is live in the settling tier.
type SettlingSnapshot struct {
	// At is ClickHouse's own clock, read BEFORE the pins.
	At time.Time
	// Pins are every (site, day) whose newest generation (both tiers) is in the settling tier.
	Pins []LivePin
	// LiveHours are the partition ids (partitionIDFor) holding a live generation (liveHours).
	LiveHours map[string]bool
}

// ReadSettlingSnapshot reads ClickHouse's clock, then every live settling pin.
func ReadSettlingSnapshot(ctx context.Context, ch *sql.DB) (*SettlingSnapshot, error) {
	snap := &SettlingSnapshot{}
	if err := ch.QueryRowContext(ctx, `SELECT now64(6, 'UTC')`).Scan(&snap.At); err != nil {
		return nil, fmt.Errorf("daystatebuilder: gc: clickhouse clock: %w", err)
	}
	rows, err := ch.QueryContext(ctx, fmt.Sprintf(`
		SELECT toString(site_id), day, built_at, generation FROM (
			SELECT site_id, day, generation, built_at, settling FROM (
				SELECT site_id, day, generation, built_at, 1 AS settling FROM %s FINAL
				UNION ALL
				SELECT site_id, day, generation, built_at, 0 AS settling FROM %s FINAL
			)
			ORDER BY site_id, day, generation DESC
			LIMIT 1 BY site_id, day
		)
		WHERE settling = 1`,
		daystate.TableName("ds_meta", daystate.Settling), daystate.TableName("ds_meta", daystate.Settled)))
	if err != nil {
		return nil, fmt.Errorf("daystatebuilder: gc: live pins: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var p LivePin
		if err := rows.Scan(&p.SiteID, &p.Day, &p.BuiltAt, &p.Generation); err != nil {
			return nil, fmt.Errorf("daystatebuilder: gc: live pins: scan: %w", err)
		}
		snap.Pins = append(snap.Pins, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("daystatebuilder: gc: live pins: rows: %w", err)
	}
	// Every pin is live until a caller that knows the site list narrows it (GCPass): a snapshot
	// read on its own can never make a partition droppable that a site-aware pass would keep.
	snap.LiveHours = liveHours(snap.Pins, nil)
	return snap, nil
}

// liveHours is the set of build-hour partitions holding a live generation of an existing site.
// sites == nil means "every site exists" (a caller that could not load the site list must never
// drop a partition because of it — see Loop.gcPass).
func liveHours(pins []LivePin, sites map[string]SiteSchedulingInput) map[string]bool {
	out := make(map[string]bool, len(pins))
	for _, p := range pins {
		if sites != nil {
			if _, ok := sites[p.SiteID]; !ok {
				continue
			}
		}
		out[partitionIDFor(p.BuiltAt)] = true
	}
	return out
}

// settlingPartitionDroppable is the collector's whole drop rule (this file's header, "Grace"):
// the partition held no live generation in the previous pass or now, and its hour ended at least
// settlingGCMargin before the previous pass's ClickHouse clock. A partition id that does not
// parse as a build hour is never dropped. prev == nil (the first pass after start) drops nothing.
func settlingPartitionDroppable(partition string, prev, cur *SettlingSnapshot) bool {
	if prev == nil || cur == nil {
		return false
	}
	start, err := time.ParseInLocation("2006-01-02 15:04:05", partition, time.UTC)
	if err != nil || partitionIDFor(start) != partition {
		return false
	}
	if prev.LiveHours[partition] || cur.LiveHours[partition] {
		return false
	}
	return !start.Add(time.Hour + settlingGCMargin).After(prev.At)
}

// settlingTables is every settling-tier physical table, ds_meta_settling included (its superseded
// rows live in the same build-hour partitions as their data).
func settlingTables() []string {
	out := []string{daystate.TableName("ds_meta", daystate.Settling)}
	for _, logical := range dataLogicalTables {
		out = append(out, daystate.TableName(logical, daystate.Settling))
	}
	return out
}

// DropSupersededSettlingPartitions drops every settling partition settlingPartitionDroppable
// allows, and returns how many it dropped and how many remain.
func DropSupersededSettlingPartitions(ctx context.Context, ch *sql.DB, prev, cur *SettlingSnapshot) (dropped, remaining int, err error) {
	for _, table := range settlingTables() {
		partitions, err := tablePartitions(ctx, ch, table)
		if err != nil {
			return dropped, remaining, fmt.Errorf("daystatebuilder: gc: list partitions of %s: %w", table, err)
		}
		for _, p := range partitions {
			if !settlingPartitionDroppable(p, prev, cur) {
				remaining++
				continue
			}
			if _, err := ch.ExecContext(ctx, fmt.Sprintf("ALTER TABLE %s DROP PARTITION '%s'", table, p)); err != nil {
				return dropped, remaining, fmt.Errorf("daystatebuilder: gc: drop partition %s of %s: %w", p, table, err)
			}
			GCDroppedPartitions.WithLabelValues(table).Inc()
			dropped++
		}
	}
	return dropped, remaining, nil
}

// DeleteSupersededSettlingRows is the collector's row-level pass: for every (site, day) pinned in
// prev — the PREVIOUS pass's snapshot — it deletes, from every settling data table, the rows of
// generations OLDER than the generation that was current at prev.At. Such a generation was
// superseded at or before prev.At, so a read still pinning it started before prev.At and has run
// past the dashboard timeout long before this pass (GCInterval later). The generation current at
// prev.At and everything newer are never touched.
//
// Why rows and not only partitions (measured on production 05-10-2026): since the read path went
// on, a viewed site's open day is rewritten every ~33 s; the busiest site's rewrites alone filled
// the CURRENT hour's partition at ~5 GiB/h, and the current hour is always live, so a partition
// drop could only ever reclaim it hours later. A by-hand run of this exact rule found 16.5 M of
// 16.85 M settling rows superseded (98 %). Lightweight DELETE (a mask, not a rewrite): reads skip
// the rows at once and the partition's own constant merges reclaim them; older partitions still go
// whole through DropSupersededSettlingPartitions. prev == nil (the first pass) deletes nothing.
func DeleteSupersededSettlingRows(ctx context.Context, ch *sql.DB, prev *SettlingSnapshot) (deleted uint64, err error) {
	if prev == nil || len(prev.Pins) == 0 {
		return 0, nil
	}
	sites := make([]string, len(prev.Pins))
	days := make([]string, len(prev.Pins))
	gens := make([]uint64, len(prev.Pins))
	for i, p := range prev.Pins {
		sites[i], days[i], gens[i] = p.SiteID, p.Day.Format("2006-01-02"), p.Generation
	}
	// indexOf finds the (site, day) in the pinned arrays; arrayElement(gens, 0) is 0 for an unpinned
	// (site, day), and `generation < 0` is false for a UInt64, so an unpinned day is never touched.
	where := `generation < arrayElement({gens:Array(UInt64)}, indexOf(arrayZip({sites:Array(UUID)}, {days:Array(Date)}), (site_id, day)))`
	args := []any{chdriver.Named("sites", sites), chdriver.Named("days", days), chdriver.Named("gens", gens)}
	for _, logical := range dataLogicalTables {
		table := daystate.TableName(logical, daystate.Settling)
		var n uint64
		if err := ch.QueryRowContext(ctx, fmt.Sprintf(`SELECT count() FROM %s WHERE %s`, table, where), args...).Scan(&n); err != nil {
			return deleted, fmt.Errorf("daystatebuilder: gc: count superseded rows in %s: %w", table, err)
		}
		if n == 0 {
			continue
		}
		if _, err := ch.ExecContext(ctx, fmt.Sprintf(`DELETE FROM %s WHERE %s`, table, where), args...); err != nil {
			return deleted, fmt.Errorf("daystatebuilder: gc: delete superseded rows in %s: %w", table, err)
		}
		deleted += n
	}
	RetentionDeletedRows.WithLabelValues("gc").Add(float64(deleted))
	return deleted, nil
}

// rehomeDue returns the pins older than age at the snapshot's clock, oldest first, capped at
// limit, skipping sites that no longer exist.
func rehomeDue(snap *SettlingSnapshot, sites map[string]SiteSchedulingInput, age time.Duration, limit int) []LivePin {
	cutoff := snap.At.Add(-age)
	var due []LivePin
	for _, p := range snap.Pins {
		if _, ok := sites[p.SiteID]; !ok {
			continue
		}
		if p.BuiltAt.Before(cutoff) {
			due = append(due, p)
		}
	}
	sort.SliceStable(due, func(i, j int) bool { return due[i].BuiltAt.Before(due[j].BuiltAt) })
	if len(due) > limit {
		due = due[:limit]
	}
	return due
}

// rehome rebuilds each due (site, day) into the tier it belongs to NOW (daystate.IsSettling), the
// same way a sweep builds a stale day, so its current generation moves to this hour's partition.
// A day past the settling horizon lands in the settled tier; its older settling row stops being
// current (newest generation wins) and its partition can go.
func (l *Loop) rehome(ctx context.Context, due []LivePin, sites map[string]SiteSchedulingInput) (int, error) {
	bySite := map[string][]LivePin{}
	var order []string
	for _, p := range due {
		if _, seen := bySite[p.SiteID]; !seen {
			order = append(order, p.SiteID)
		}
		bySite[p.SiteID] = append(bySite[p.SiteID], p)
	}
	rebuilt := 0
	now := time.Now()
	for _, siteID := range order {
		site := sites[siteID]
		loc, err := time.LoadLocation(site.TZ)
		if err != nil {
			continue // the sweep skips an unparseable timezone the same way
		}
		var settled, settling []daystate.DayCandidate
		for _, p := range bySite[siteID] {
			day := time.Date(p.Day.Year(), p.Day.Month(), p.Day.Day(), 0, 0, 0, 0, loc)
			dStart, dEnd := localDayBounds(day, loc)
			rows, err := daystate.EstimateRowCount(ctx, l.CH, siteID, dStart, dEnd)
			if err != nil {
				return rebuilt, fmt.Errorf("daystatebuilder: rehome: estimate %s %s: %w", siteID, day.Format("2006-01-02"), err)
			}
			cand := daystate.DayCandidate{Day: day, RowEstimate: rows}
			if daystate.IsSettling(day, loc, now) {
				settling = append(settling, cand)
			} else {
				settled = append(settled, cand)
			}
		}
		for _, group := range []struct {
			cands []daystate.DayCandidate
			tier  daystate.Tier
		}{{settled, daystate.Settled}, {settling, daystate.Settling}} {
			for _, chunk := range daystate.PlanChunks(group.cands, l.Cfg.RowBudget) {
				// The watermark is read immediately before each build, as BuildChunkInput requires.
				lsn, commitTime, err := l.watermark(ctx)
				if err != nil {
					return rebuilt, fmt.Errorf("daystatebuilder: rehome: watermark: %w", err)
				}
				start := time.Now()
				res, err := l.buildChunk(ctx, daystate.BuildChunkInput{
					SiteID: siteID, TZ: site.TZ, Loc: loc, Days: chunk.Days,
					Tier: group.tier, BuiltLSN: lsn, BuiltCommitTime: commitTime,
				})
				BuildSeconds.WithLabelValues(group.tier.String()).Observe(time.Since(start).Seconds())
				if err != nil {
					return rebuilt, fmt.Errorf("daystatebuilder: rehome: build %s: %w", siteID, err)
				}
				rebuilt += len(res.Days)
				RehomedDays.Add(float64(len(res.Days)))
				slog.Info("daystate: rehomed", "site_id", siteID, "tier", group.tier.String(),
					"days", len(res.Days), "generation", res.Generation, "elapsed", time.Since(start).String())
			}
		}
	}
	return rebuilt, nil
}

// GCPass runs one collector pass against prev (the previous pass's snapshot, nil on the first)
// and returns the snapshot the next pass must be given. Errors are logged, never fatal: a failed
// pass leaves state on disk for the next one and never touches what a read can see. When the
// snapshot itself cannot be read, prev is returned unchanged, so the grace rule always compares
// two real snapshots. Exported for the integration tests; the loop is its only production caller.
func (l *Loop) GCPass(ctx context.Context, prev *SettlingSnapshot) *SettlingSnapshot {
	start := time.Now()
	cur, err := ReadSettlingSnapshot(ctx, l.CH)
	if err != nil {
		slog.Error("daystate: gc: snapshot failed", "error", err)
		return prev
	}
	siteList, err := LoadSiteSchedulingInputs(ctx, l.pg(), time.Now(), false, 0)
	var sites map[string]SiteSchedulingInput
	if err != nil {
		// Without the site list every pin counts as live (liveHours(nil)): an unknown site is
		// never a reason to drop. Re-homing needs each site's timezone, so it waits a pass.
		slog.Error("daystate: gc: load sites failed; dropping only by pins, no re-home", "error", err)
	} else {
		sites = make(map[string]SiteSchedulingInput, len(siteList))
		for _, s := range siteList {
			sites[s.SiteID] = s
		}
	}
	cur.LiveHours = liveHours(cur.Pins, sites)

	failed := false
	dropped, remaining, err := DropSupersededSettlingPartitions(ctx, l.CH, prev, cur)
	if err != nil {
		failed = true
		slog.Error("daystate: gc: settling partitions", "error", err)
	}
	SettlingPartitions.Set(float64(remaining))

	rowsDeleted, err := DeleteSupersededSettlingRows(ctx, l.CH, prev)
	if err != nil {
		failed = true
		slog.Error("daystate: gc: superseded settling rows", "error", err)
	}

	gcRows, err := GCSupersededGenerations(ctx, l.CH)
	if err != nil {
		failed = true
		slog.Error("daystate: gc: settled superseded generations", "error", err)
	}

	rehomed := 0
	if sites != nil {
		due := rehomeDue(cur, sites, l.Cfg.RehomeAge, maxRehomePerPass)
		rehomed, err = l.rehome(ctx, due, sites)
		if err != nil {
			failed = true
			slog.Error("daystate: gc: rehome", "error", err)
		}
	}

	// 5. The state of sites Postgres no longer has (orphans.go). Last, and on its own Postgres
	// read: it needs every site that still exists INCLUDING soft-deleted ones, which the
	// scheduling list above deliberately leaves out, and it must read ClickHouse before Postgres.
	var orphans OrphanSweep
	if l.Cfg.OrphanGCEnabled {
		octx, cancel := context.WithTimeout(ctx, orphanPassTimeout)
		orphans, err = DeleteOrphanSites(octx, l.CH, l.pg())
		cancel()
		if err != nil {
			failed = true
			slog.Error("daystate: gc: orphan sites", "sites", orphans.Sites, "orphans", orphans.Orphans,
				"deleted", orphans.Deleted, "error", err)
		}
	}

	if !failed {
		GCLastSuccessTimestamp.SetToCurrentTime()
	}
	slog.Info("daystate: gc pass", "dropped_partitions", dropped, "remaining_partitions", remaining, "settling_rows_deleted", rowsDeleted,
		"settled_rows_deleted", gcRows, "rehomed_days", rehomed, "live_hours", len(cur.LiveHours),
		"orphan_sites_deleted", orphans.Deleted, "orphan_rows_deleted", orphans.Rows,
		"elapsed", time.Since(start).String())
	return cur
}
