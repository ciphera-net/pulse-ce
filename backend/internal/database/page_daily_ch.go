package database

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/lib/pq"

	"github.com/ciphera/pulse-backend/internal/metrics"
)

// ─── page_daily: a ClickHouse table only (PUL-17, Phase 2) ──────────────────────────────────────
//
// Design, measurements, rollout and retirement: an internal note
//
// page_daily has two readers: the Pages tab's trend column (AttachPageTrends, pages_table.go) and
// the page-decay watcher (LoadPageDecaySite, page_decay.go). Both read the ClickHouse table
// `pulse.page_daily`, which the legacy aggregator writes (aggregatePageDaily). The Postgres table
// of the same name was dual-written during the move, copied into ClickHouse once (10-10-2026), and
// then retired: there is no Postgres page_daily any more, and no Postgres implementation of
// either reader.
//
// ══════════════════════════════════════════════════════════════════════════
// 🔴 WHY A CLICKHOUSE TABLE, AND NOT THE SAME NUMBERS READ STRAIGHT FROM pulse.events
// ══════════════════════════════════════════════════════════════════════════
// Two reasons, each sufficient on its own, both measured on production 09-10-2026 (read only):
//
//  1. page_daily outlives raw events BY DESIGN (migration 186: "a page's peak cannot be read from
//     raw events, which purge per-site"). Postgres retention never touches it; pulse.events loses a
//     site's rows with its retention (the CDC stream carries the Postgres purge). One production
//     site with a 6-month retention already holds 23 days of page history (from 18-03) that exist
//     in page_daily and in no event table, and every 6-month site gains another such day daily.
//     Reading events would silently shorten the Pages tab's prior window and, for any site whose
//     retention falls under the detector's 104 days, turn every page into "short_history".
//     Retiring the Postgres table afterwards would DELETE that history.
//  2. The decay watcher asks per path, and `path` is not in pulse.events' sorting key
//     (site_id, timestamp, id): one path's series reads every event the site has in the window.
//     Measured on the busiest site (11 days of history so far): 0.8 s and 1.07 GiB read for ONE
//     path; the watcher asks up to 1,000 of them per site per pass. Batched it is still ~5 s and
//     ~4 GiB a pass, hourly, and grows ~10x as the window fills. The rollup is ~8x fewer rows than
//     the pageviews it summarises and its sorting key is (site_id, date, path).
//
// ══════════════════════════════════════════════════════════════════════════
// 🔑 HOW A DAY IS REWRITTEN WITHOUT REWRITING IT: ReplacingMergeTree(version, deleted)
// ══════════════════════════════════════════════════════════════════════════
// A day's rewrite is an upsert of CHANGED rows plus a prune of vanished paths (pagedaily.go: the
// prune is what keeps a path whose only session was convicted from staying in the rollup
// forever). ClickHouse has no row UPDATE or DELETE on the hot path, so the two halves are
// inserts into a ReplacingMergeTree keyed (site_id, date, path):
//
//   - a CHANGED or NEW path: a row with the new numbers at a higher `version`;
//   - a VANISHED path: a tombstone (`deleted = 1`) at a higher `version`.
//
// Readers use FINAL and `deleted = 0`, so each key shows its newest version, or nothing. The
// writer computes the difference against ClickHouse's own current rows (PageDailyCHDiff) and
// inserts only that: the busiest site's day holds ~40,000 paths and is rewritten every minute, and
// writing all of them each time is the PULSE-193 write storm one database over.
//
// `version` is the writer's read start (aggregatePageDaily's `SELECT now()` on Postgres, in
// microseconds): the newest READ wins a key, whichever write lands last. Two passes over one day
// cannot interleave inside the aggregator (it holds a distributed lock), but a page-rule
// reprocess (internal/reprocess) runs outside it; a path one pass found and a later pass did not
// can then survive until the day's next rewrite.

// CHPageTrendsSurface is the CH_READ_<SURFACE> name of the Pages tab's trend read —
// CH_READ_PAGE_TRENDS.
const CHPageTrendsSurface = "page_trends"

// CHPageDecaySurface is the CH_READ_<SURFACE> name of the page-decay watcher's per-site read —
// CH_READ_PAGE_DECAY.
const CHPageDecaySurface = "page_decay"

// PageDailyPoint is one (path, site-local day) of the rollup: the day's countable pageviews on
// that path. Day is the calendar date at UTC midnight (how both drivers scan a DATE / Date).
type PageDailyPoint struct {
	Path      string
	Day       time.Time
	Pageviews int64
}

// sortPageDailyPoints orders points (path, day) so both engines return the same slice and a shadow
// comparison compares like with like; neither SQL orders them (the caller buckets by key).
func sortPageDailyPoints(pts []PageDailyPoint) {
	sort.Slice(pts, func(i, j int) bool {
		if pts[i].Path != pts[j].Path {
			return pts[i].Path < pts[j].Path
		}
		return pts[i].Day.Before(pts[j].Day)
	})
}

// ─── the ClickHouse statements (executed by internal/analytics/chdash and chwriter) ─────────────
//
// Every read is FINAL with `deleted = 0` (each key its newest version; a tombstone hides it —
// FINAL alone already does that on a ReplacingMergeTree(version, deleted), measured on 25.8.33.6;
// `deleted = 0` states the rule in the statement so it survives anyone removing FINAL) and
// do_not_merge_across_partitions_select_final (every version of a key shares its month
// partition, PARTITION BY toYYYYMM(date)). Parameters are server-side ({name:Type}); the path
// list is an Array(String) parameter, never interpolated.

// PageDailyCHTrendSQL is AttachPageTrends' read: the given paths' days in [from, to].
const PageDailyCHTrendSQL = `
	SELECT path, date, toInt64(pageviews)
	FROM pulse.page_daily FINAL
	WHERE site_id = {site_id:UUID} AND deleted = 0
		AND date >= {from:Date} AND date <= {to:Date}
		AND path IN {paths:Array(String)}
	SETTINGS do_not_merge_across_partitions_select_final = 1`

// PageDailyCHDecayCandidatesSQL is ListDecayCandidatePaths on ClickHouse: the paths with a row in
// [from, to], most pageviews first, ties by path in BYTE order — Postgres orders them `COLLATE
// "C"`, which is byte order too, and a ClickHouse String compares bytes.
//
// ⚠️ The parameter is `candidates_n`, not `limit`: a query parameter named `limit` is refused on
// 25.8.33.6 ("Cannot parse quoted string: expected opening quote", measured) — it collides with
// the `limit` setting of the same name.
const PageDailyCHDecayCandidatesSQL = `
	SELECT path
	FROM pulse.page_daily FINAL
	WHERE site_id = {site_id:UUID} AND deleted = 0
		AND date >= {from:Date} AND date <= {to:Date}
	GROUP BY path
	ORDER BY sum(pageviews) DESC, path ASC
	LIMIT {candidates_n:UInt32}
	SETTINGS do_not_merge_across_partitions_select_final = 1`

// PageDailyCHDecaySiteDaysSQL is SiteDays on ClickHouse: the days in [from, to] holding any row.
const PageDailyCHDecaySiteDaysSQL = `
	SELECT DISTINCT date
	FROM pulse.page_daily FINAL
	WHERE site_id = {site_id:UUID} AND deleted = 0
		AND date >= {from:Date} AND date <= {to:Date}
	ORDER BY date
	SETTINGS do_not_merge_across_partitions_select_final = 1`

// PageDailyCHDecaySeriesSQL is PathSeries on ClickHouse for every candidate at once: one read of the
// site's window instead of one per path (path is the LAST key column, so a per-path read scans the
// whole window anyway).
const PageDailyCHDecaySeriesSQL = `
	SELECT path, date, toInt64(pageviews)
	FROM pulse.page_daily FINAL
	WHERE site_id = {site_id:UUID} AND deleted = 0
		AND date >= {from:Date} AND date <= {to:Date}
		AND path IN {paths:Array(String)}
	ORDER BY path, date
	SETTINGS do_not_merge_across_partitions_select_final = 1`

// PageDailyCHCurrentDaySQL is the writer's read of one (site, day)'s live rows with their versions,
// the left side of PageDailyCHDiff.
const PageDailyCHCurrentDaySQL = `
	SELECT path, toInt64(pageviews), toInt64(visitors), version
	FROM pulse.page_daily FINAL
	WHERE site_id = {site_id:UUID} AND date = {date:Date} AND deleted = 0
	SETTINGS do_not_merge_across_partitions_select_final = 1`

// PageDailyCHDaySumSQL is the drift check's stored side (aggregator.PreviewRange,
// PageDailyStoredPageviews): one site-local day's pageviews summed over its live paths, and how
// many live paths hold them — 0 means the day has no row at all.
const PageDailyCHDaySumSQL = `
	SELECT toInt64(sum(pageviews)), count()
	FROM pulse.page_daily FINAL
	WHERE site_id = {site_id:UUID} AND date = {date:Date} AND deleted = 0
	SETTINGS do_not_merge_across_partitions_select_final = 1`

// PageDailyCHInsertSQL is the writer's batch insert (rows and tombstones alike).
const PageDailyCHInsertSQL = `INSERT INTO pulse.page_daily (site_id, date, path, pageviews, visitors, version, deleted)`

// PageDailyCHCountSiteSQL counts a site's live rows (what a reset or a deletion reports).
const PageDailyCHCountSiteSQL = `
	SELECT count()
	FROM pulse.page_daily FINAL
	WHERE site_id = {site_id:UUID} AND deleted = 0
	SETTINGS do_not_merge_across_partitions_select_final = 1`

// PageDailyCHAnySiteSQL lists every site holding ANY physical row — live, superseded or a
// tombstone — the orphan sweep's input (SweepPageDailyCHOrphans). Deliberately without FINAL and
// without `deleted = 0`: a tombstone carries its path too, so a site whose every row is a
// tombstone still holds path strings and must still be found.
const PageDailyCHAnySiteSQL = `
	SELECT DISTINCT toString(site_id)
	FROM pulse.page_daily`

// PageDailyCHDeleteSiteSQL removes every row of one site — live rows, superseded versions and
// tombstones alike — for a site that was deleted (SweepPageDailyCHOrphans) or reset
// (ResetPageDailyCH).
//
// 🔴 A MUTATION (`ALTER TABLE … DELETE`), NOT A TOMBSTONE AND NOT A LIGHTWEIGHT `DELETE FROM`,
// because paths can carry personal data and erasure has to reach the disk:
//   - a tombstone keeps the key, and the key includes the path, so it would keep the path string
//     forever;
//   - a lightweight `DELETE FROM` only masks rows (`_row_exists`); they stay on disk until the
//     part is merged again, which for an old month's partition may be never. It also needs
//     `ALTER UPDATE(_row_exists)` on 25.8 (measured), a stranger grant than this one.
//
// The mutation rewrites every part holding the site's rows without them; the old parts are
// removed after old_parts_lifetime. Sites are deleted rarely and the table is small, so the
// rewrite costs nothing that matters. `mutations_sync = 1` makes the statement return only when the
// mutation is done, so the next sweep cannot find the site again and queue a second one. Needs
// exactly `ALTER DELETE ON pulse.page_daily` (measured on 25.8.33.6, as the restricted writer).
// The mutation's own record (system.mutations) keeps the site's UUID, never a path.
const PageDailyCHDeleteSiteSQL = `ALTER TABLE pulse.page_daily DELETE WHERE site_id = {site_id:UUID} SETTINGS mutations_sync = 1`

// ─── the diff ─────────────────────────────────────────────────────────────────────────────────

// PageDailyCHDiff returns what makes ClickHouse's live rows for one (site, day) equal next:
// every path of next whose numbers differ from current (or that current lacks), and every path
// of current that next lacks. An unchanged path is written NOT AT ALL (PULSE-193: the busiest
// site's day is rewritten every minute). Output order is by path, so a write is deterministic.
func PageDailyCHDiff(current, next []PageDailyRow) (upserts []PageDailyRow, tombstones []string) {
	have := make(map[string]PageDailyRow, len(current))
	for _, r := range current {
		have[r.Path] = r
	}
	want := make(map[string]struct{}, len(next))
	for _, r := range next {
		want[r.Path] = struct{}{}
		if cur, ok := have[r.Path]; ok && cur.Pageviews == r.Pageviews && cur.Visitors == r.Visitors {
			continue
		}
		upserts = append(upserts, r)
	}
	for _, r := range current {
		if _, ok := want[r.Path]; !ok {
			tombstones = append(tombstones, r.Path)
		}
	}
	sort.Slice(upserts, func(i, j int) bool { return upserts[i].Path < upserts[j].Path })
	sort.Strings(tombstones)
	return upserts, tombstones
}

// ─── the writer seam ──────────────────────────────────────────────────────────────────────────

// PageDailyCHWrite is what one day's write changed on ClickHouse.
type PageDailyCHWrite struct {
	Upserted   int
	Tombstoned int
}

// PageDailyCHWriter writes pulse.page_daily. It is implemented by internal/analytics/chwriter over
// pulse-backend's ClickHouse WRITE identity (CLICKHOUSE_WRITER_*), which this package cannot
// import (chwriter imports database), and installed at boot (SetPageDailyCHWriter).
type PageDailyCHWriter interface {
	// WriteDay makes the live rows of (siteID, day) equal rows: it reads the current rows, and
	// inserts PageDailyCHDiff's upserts and tombstones at version. day is the site-local calendar
	// date (its Y-M-D; the clock part is ignored).
	WriteDay(ctx context.Context, siteID string, day time.Time, version uint64, rows []PageDailyRow) (PageDailyCHWrite, error)
	// DeleteSite removes every row of siteID (PageDailyCHDeleteSiteSQL) and returns how many of
	// them were live before it.
	DeleteSite(ctx context.Context, siteID string) (int64, error)
	// Sites returns every site holding any physical row (PageDailyCHAnySiteSQL).
	Sites(ctx context.Context) ([]string, error)
}

var (
	pageDailyCHWriterMu sync.RWMutex
	pageDailyCHWriter   PageDailyCHWriter
)

// SetPageDailyCHWriter installs the ClickHouse page_daily writer (cmd/server at boot). nil
// uninstalls: the aggregator then writes page_daily nowhere (staging and local development run no
// ClickHouse; cmd/server refuses the page_daily readers on without a writer).
func SetPageDailyCHWriter(w PageDailyCHWriter) {
	pageDailyCHWriterMu.Lock()
	pageDailyCHWriter = w
	pageDailyCHWriterMu.Unlock()
}

func currentPageDailyCHWriter() PageDailyCHWriter {
	pageDailyCHWriterMu.RLock()
	defer pageDailyCHWriterMu.RUnlock()
	return pageDailyCHWriter
}

// PageDailyCHWriterInstalled reports whether the aggregator writes page_daily (to ClickHouse, its
// only store).
func PageDailyCHWriterInstalled() bool { return currentPageDailyCHWriter() != nil }

// pageDailyCHVersion is the version a write made from a read at readStart carries: microseconds
// since the epoch on the Postgres clock, the domain every page_daily version is in (the rows
// copied from the retired Postgres table on 10-10-2026 carry their updated_at in the same domain).
func pageDailyCHVersion(t time.Time) uint64 {
	us := t.UnixMicro()
	if us < 0 {
		return 0
	}
	return uint64(us)
}

// WritePageDailyDayCH writes one site-local day's page_daily rows to ClickHouse — page_daily's
// only store (aggregatePageDaily). With no writer installed it does nothing: there is then no
// page_daily anywhere (cmd/server refuses the readers on in that state; cmd/recompute-daily-stats
// refuses -apply).
//
// 🔴 A FAILURE IS RETURNED, NEVER LOGGED AND DROPPED. The caller fails the day, so
// legacy_aggregator_state is not stamped and the day is due again next cycle (aggregateSite):
// a ClickHouse write that has quietly stopped would leave the table the readers use frozen at
// whatever it last held, which reads exactly like a page with no traffic. A retry of an unchanged
// day writes nothing (PageDailyCHDiff).
func (c *Client) WritePageDailyDayCH(ctx context.Context, siteID string, day, readStart time.Time, rows []PageDailyRow) error {
	w := currentPageDailyCHWriter()
	if w == nil {
		return nil
	}
	res, err := w.WriteDay(ctx, siteID, day, pageDailyCHVersion(readStart), rows)
	if err != nil {
		metrics.PageDailyCHWriteFailures.Inc()
		return fmt.Errorf("page_daily clickhouse: %w", err)
	}
	metrics.PageDailyCHRowsWritten.WithLabelValues("row").Add(float64(res.Upserted))
	metrics.PageDailyCHRowsWritten.WithLabelValues("tombstone").Add(float64(res.Tombstoned))
	return nil
}

// ErrPageDailyNotOnPostgres is a page_daily read the router sent to its Postgres leaf: the
// surface's CH_READ_ flag (CH_READ_PAGE_TRENDS, CH_READ_PAGE_DECAY) is not on, or no router is
// installed. page_daily is a ClickHouse table only since the Postgres table was retired, so there
// is no Postgres answer to give — never an empty one, which would read as "no traffic".
// cmd/server refuses either surface off while the writer is installed.
var ErrPageDailyNotOnPostgres = errors.New("page_daily is a ClickHouse table only: its CH_READ_ surface must be on")

// ErrPageDailyCHUnconfigured is a ClickHouse page_daily operation with no writer installed.
var ErrPageDailyCHUnconfigured = errors.New("page_daily clickhouse writer not configured")

// ResetPageDailyCH removes every ClickHouse page_daily row of siteID — page_daily's part of an
// analytics reset (the handler calls it after ResetSiteData commits). With no writer installed it
// does nothing: nothing was ever written.
//
// A deletion, not tombstones (PageDailyCHDeleteSiteSQL): the person asked for the site's analytics
// to be erased, and a tombstone would keep every path string. A pass that READ before the reset
// and writes after it can still put rows back; the day's next rewrite — over the reset's now-empty
// events — tombstones them.
func (c *Client) ResetPageDailyCH(ctx context.Context, siteID string) (int64, error) {
	w := currentPageDailyCHWriter()
	if w == nil {
		return 0, nil
	}
	n, err := w.DeleteSite(ctx, siteID)
	if err != nil {
		metrics.PageDailyCHWriteFailures.Inc()
		return 0, fmt.Errorf("page_daily clickhouse reset: %w", err)
	}
	return n, nil
}

// ─── the drift check's stored side ───────────────────────────────────────────────────────────

// PageDailyStoredCHArm reads one site-local day's stored pageviews from pulse.page_daily
// (PageDailyCHDaySumSQL): their sum over the day's live paths, and whether the day holds any row.
// Installed by the command that runs the drift check (cmd/recompute-daily-stats) with the
// read-only dashboard identity; day is the calendar date (its Y-M-D; the clock part is ignored).
type PageDailyStoredCHArm func(ctx context.Context, siteID string, day time.Time) (pageviews int64, ok bool, err error)

var (
	pageDailyStoredCHArmMu sync.RWMutex
	pageDailyStoredCHArm   PageDailyStoredCHArm
)

// SetPageDailyStoredCHArm installs the drift check's ClickHouse read. nil uninstalls.
func SetPageDailyStoredCHArm(a PageDailyStoredCHArm) {
	pageDailyStoredCHArmMu.Lock()
	pageDailyStoredCHArm = a
	pageDailyStoredCHArmMu.Unlock()
}

// ErrPageDailyStoredUnconfigured is the drift check run with no ClickHouse read installed: page_daily
// is a ClickHouse table only, so there is nothing else to compare the live count against.
var ErrPageDailyStoredUnconfigured = errors.New("page_daily is a ClickHouse table only: the drift check needs CLICKHOUSE_ADDR and the read-only CLICKHOUSE_USERNAME/PASSWORD")

// PageDailyStoredPageviews returns one site-local day's pageviews as page_daily stores them, summed
// over the day's paths, and whether the day holds any row — the stored side of the drift check
// (aggregator.PreviewRange), which compares it with a live count of the same events on Postgres.
// With no ClickHouse read installed it is an error, never "no row": a check that silently compared
// against nothing would report every day with traffic as drift, or none.
func (c *Client) PageDailyStoredPageviews(ctx context.Context, siteID string, day time.Time) (int64, bool, error) {
	pageDailyStoredCHArmMu.RLock()
	arm := pageDailyStoredCHArm
	pageDailyStoredCHArmMu.RUnlock()
	if arm == nil {
		return 0, false, ErrPageDailyStoredUnconfigured
	}
	return arm(ctx, siteID, day)
}

// ─── deleted sites: the orphan sweep ──────────────────────────────────────────────────────────

// PageDailyCHSweep is what one orphan sweep did.
type PageDailyCHSweep struct {
	// Sites is how many sites ClickHouse held rows for; Orphans how many of them Postgres no
	// longer has; Deleted how many of those were removed this pass.
	Sites, Orphans, Deleted int
}

// SweepPageDailyCHOrphans removes the ClickHouse page_daily rows of every site that no longer
// exists in Postgres — the ClickHouse half of a site deletion, whichever path deleted it.
//
// 🔴 WHY A SWEEP AND NOT A CALL FROM EACH DELETE PATH. pulse.page_daily has no foreign key to
// `sites` (the retired Postgres table went with its site through one), is outside the CDC stream
// and has no TTL, so nothing removes a deleted site's rows unless something here does, and paths
// can carry personal data. A site is hard-deleted by at least four paths today — the soft-delete purge
// (internal/retention, purgeSite), PermanentDeleteSiteHandler (DeleteSite), an organization
// deletion (DeleteSitesByOrganizationID) and a person's erasure (DeleteOrphanSitesByUserID) — and
// a fifth added later would silently leak. Comparing the two stores converges whatever deleted the
// site, and also catches a row a write put back after the site was deleted (the aggregator
// read the site's events, then the site went, then the insert landed).
//
// "Absent" means absent from `sites` AT ALL: a soft-deleted site still has its row there (and its
// events and everything else until the purge) and keeps its ClickHouse rows until the
// purge deletes it. Filtering on deleted_at here would erase a site that can still be restored.
//
// ORDER: ClickHouse is read first, Postgres second, and Postgres on the PRIMARY. A site only gets
// ClickHouse rows after the aggregator found it in Postgres, so any site in the ClickHouse list
// that Postgres does not know when it is read afterwards was deleted. The standby could lag behind
// a site created a moment ago and condemn it.
//
// 🔴 THE GUARD: when ClickHouse holds two or more sites and Postgres knows NONE of them, the pass
// refuses and fails. That is not what deletions look like, it is what pairing this table with the
// wrong database looks like (a staging Postgres against production's ClickHouse would otherwise
// erase every site). A refusal is a failure like any other.
//
// A FAILURE IS RETURNED, NEVER SWALLOWED, and counted in pulse_page_daily_ch_write_failures_total
// (once per failed pass): the caller (the aggregator) logs it and runs the sweep again next cycle.
// One orphan that fails does not stop the others; the pass still fails. No writer installed: a
// no-op.
func (c *Client) SweepPageDailyCHOrphans(ctx context.Context) (res PageDailyCHSweep, err error) {
	w := currentPageDailyCHWriter()
	if w == nil {
		return res, nil
	}
	defer func() {
		if err != nil {
			metrics.PageDailyCHWriteFailures.Inc()
		}
	}()
	chSites, err := w.Sites(ctx)
	if err != nil {
		return res, fmt.Errorf("page_daily clickhouse orphan sweep: list sites: %w", err)
	}
	res.Sites = len(chSites)
	if len(chSites) == 0 {
		return res, nil
	}
	known, err := c.existingSiteIDs(ctx, chSites)
	if err != nil {
		return res, fmt.Errorf("page_daily clickhouse orphan sweep: read sites: %w", err)
	}
	orphans, err := pageDailyCHOrphans(chSites, known)
	if err != nil {
		return res, err
	}
	res.Orphans = len(orphans)
	var errs []error
	for _, siteID := range orphans {
		if _, derr := w.DeleteSite(ctx, siteID); derr != nil {
			errs = append(errs, fmt.Errorf("site %s: %w", siteID, derr))
			continue
		}
		res.Deleted++
		metrics.PageDailyCHOrphansDeleted.Inc()
	}
	if len(errs) > 0 {
		return res, fmt.Errorf("page_daily clickhouse orphan sweep: %d of %d deletions failed: %w", len(errs), len(orphans), errors.Join(errs...))
	}
	return res, nil
}

// pageDailyCHOrphans returns the ClickHouse sites Postgres does not know, in input order, or an
// error when Postgres knows none of two or more (SweepPageDailyCHOrphans' guard).
func pageDailyCHOrphans(chSites []string, known map[string]bool) ([]string, error) {
	var orphans []string
	for _, s := range chSites {
		if !known[s] {
			orphans = append(orphans, s)
		}
	}
	if len(chSites) >= 2 && len(orphans) == len(chSites) {
		return nil, fmt.Errorf("page_daily clickhouse orphan sweep: refusing to delete: Postgres knows none of the %d sites ClickHouse holds (is this the right database?)", len(chSites))
	}
	return orphans, nil
}

// existingSiteIDs returns which of ids have a row in `sites` — any row, soft-deleted included — on
// the PRIMARY (SweepPageDailyCHOrphans' doc comment).
func (c *Client) existingSiteIDs(ctx context.Context, ids []string) (map[string]bool, error) {
	rows, err := c.primaryDB().QueryContext(ctx, `SELECT id::text FROM sites WHERE id = ANY($1::uuid[])`, pq.Array(ids))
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
