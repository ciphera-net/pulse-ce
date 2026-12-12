package database

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/lib/pq"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// ─── funnel_daily: a ClickHouse table only (PUL-17, Phase 2) ────────────────────────────────────
//
// Design, measurements, rollout and retirement: an internal note
// Why: an internal note
//
// funnel_daily is read by the saved-funnel stats, the funnel list and the trends
// (readFunnelStatsMerged / readFunnelTrendsMerged, funnels_rollup_read.go) for every closed,
// writer-confirmed day of an unfiltered whole-day range — whatever CH_READ_FUNNELS says, because
// that flag routes the LIVE scans only. The read goes through routeRead under its own surface,
// CHFunnelRollupSurface (CH_READ_FUNNEL_ROLLUP), and is served by ClickHouse's pulse.funnel_daily.
// The Postgres table of the same name (migration 209) was dual-written during the move, copied into
// ClickHouse once, and then retired: there is no Postgres funnel_daily any more, so with the surface
// not on the read is a classified error (ErrFunnelDailyNotOnPostgres), never an empty answer.
//
// ══════════════════════════════════════════════════════════════════════════
// 🔴 WHY A CLICKHOUSE TABLE, AND NOT CLOSED DAYS COMPUTED LIVE
// ══════════════════════════════════════════════════════════════════════════
// funnel_daily is a per-day materialisation and is what keeps a long saved-funnel range cheap.
// Measured on production ClickHouse 10-10-2026 (the audit, §3): the whole-range live arm on the
// busiest site with only ~10 days of history read 1.37 GiB and peaked at 560–585 MiB against the
// dashboard profile's 1 GB cap; a site of that size with a full 31 days would read ~3× that. A
// range past DASHBOARD_CH_MAX_RANGE would fan out per day on Postgres. Neither is a retirement.
//
// ══════════════════════════════════════════════════════════════════════════
// 🔑 CLICKHOUSE FIRST, INSIDE THE WRITER'S TRANSACTION (the Journeys order, not page_daily's)
// ══════════════════════════════════════════════════════════════════════════
// The writer is the shared rollup writer's `funnels` kind (internal/aggregator/funnels_rollup.go):
// one Postgres transaction per (site, day) that holds the day's advisory lock, computes every
// funnel's day, then clears rollup_state's dirty mark and stamps computed_at
// (WriteKindRollupForDay). The ClickHouse write — the day's only store — runs INSIDE that
// transaction, BEFORE the commit:
//
//   - ClickHouse refuses → the writer returns the error, the transaction rolls back: rollup_state
//     does not change, so a dirty day stays dirty and is offered again. The readers gate on
//     rollup_state, so they never read a ClickHouse day the writer did not finish.
//   - ClickHouse accepts, the commit fails → ClickHouse holds a computation rollup_state does not
//     record. The day stays due (or dirty) and the retry writes it again (a no-op when unchanged).
//   - no writer installed and a funnel to store → the day fails the same way
//     (ErrFunnelDailyCHUnconfigured): a day stored nowhere is never recorded as computed.
//
// The opposite order (page_daily's: after the commit) is the unsafe one HERE: page_daily's day
// stays due through legacy_aggregator_state, which the aggregator stamps only after the
// ClickHouse write. This writer's progress marker, rollup_state, is committed by this
// transaction, so a ClickHouse write that failed after it would leave a confirmed day that is
// never offered again (only today, the two days before it and dirty days are due —
// rollup_writer.go buildDueList), and the reader would serve it stale for good.
//
// ══════════════════════════════════════════════════════════════════════════
// 🔑 VERSIONS: ReplacingMergeTree(version, deleted) UNDER THE DAY'S ADVISORY LOCK
// ══════════════════════════════════════════════════════════════════════════
// A day's rewrite writes CHANGED steps and prunes steps a funnel no longer has. In ClickHouse
// terms (as for page_daily) a changed step is a row at a higher `version` and a pruned step a
// tombstone (`deleted = 1`); readers use FINAL and `deleted = 0`. Every writer of a (site, day) —
// the rollup writer and its backfill (WriteKindRollupRange) — holds that day's rollup advisory
// lock while it writes, so writes of one day are serialised, and each writes at max(its read
// start, the highest version any row of the day already carries + 1) (FunnelDailyCHVersion): the
// newest write of a key always wins, whichever clock read it took. (The rows copied from the
// retired Postgres table carry versions in the same domain, read under the same lock.)
// The read start alone would not do: it is the transaction's start (Postgres now()), taken BEFORE
// the lock wait, so a writer that began first but got the lock second would otherwise write the
// newer data at the lower version.

// CHFunnelRollupSurface is the CH_READ_<SURFACE> name of the saved-funnel readers' stored-day read
// — CH_READ_FUNNEL_ROLLUP. Distinct from CHFunnelsSurface (the live scans) and CHFunnelDailySurface
// (the writer's own day read of raw events).
const CHFunnelRollupSurface = "funnel_rollup"

// FunnelDailyStoredRow is one stored funnel_daily row as the saved-funnel readers fold it.
type FunnelDailyStoredRow struct {
	// Date is the site-local day, YYYY-MM-DD.
	Date    string
	StepNo  int
	Reached int64
	// FromPrev/FromEntry are the raw transition samples; nil when the read asked for counts only.
	FromPrev  []float64
	FromEntry []float64
}

// sortFunnelDailyStoredRows orders rows (date, step) so both engines return the same slice.
func sortFunnelDailyStoredRows(rows []FunnelDailyStoredRow) {
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Date != rows[j].Date {
			return rows[i].Date < rows[j].Date
		}
		return rows[i].StepNo < rows[j].StepNo
	})
}

// ─── the ClickHouse statements (executed by internal/analytics/chdash and chwriter) ─────────────
//
// Every read of live rows is FINAL with `deleted = 0` (each key its newest version; a tombstone
// hides it — FINAL alone already does on a ReplacingMergeTree(version, deleted), `deleted = 0`
// states the rule in the statement so it survives anyone removing FINAL) and
// do_not_merge_across_partitions_select_final (every version of a key shares its month partition).
// Parameters are server-side ({name:Type}); dates go as YYYY-MM-DD text (the native driver renders
// a time.Time parameter as epoch seconds, which a Date parameter refuses: code 457).

// FunnelDailyCHRowsSQL is the saved-funnel stats' stored-day read: one funnel's rows on the given
// days, with their samples.
const FunnelDailyCHRowsSQL = `
	SELECT toString(date), toInt64(step_no), toInt64(reached), from_prev_times, from_entry_times
	FROM pulse.funnel_daily FINAL
	WHERE site_id = {site_id:UUID} AND funnel_id = {funnel_id:UUID} AND deleted = 0
		AND date IN {dates:Array(Date)}
	SETTINGS do_not_merge_across_partitions_select_final = 1`

// FunnelDailyCHCountsSQL is the trends' stored-day read: the same rows without the samples the
// trend never uses.
const FunnelDailyCHCountsSQL = `
	SELECT toString(date), toInt64(step_no), toInt64(reached)
	FROM pulse.funnel_daily FINAL
	WHERE site_id = {site_id:UUID} AND funnel_id = {funnel_id:UUID} AND deleted = 0
		AND date IN {dates:Array(Date)}
	SETTINGS do_not_merge_across_partitions_select_final = 1`

// FunnelDailyCHCurrentDaySQL is the writer's read of one (site, day)'s live rows, every funnel: the
// left side of FunnelDailyCHDiff.
const FunnelDailyCHCurrentDaySQL = `
	SELECT toString(funnel_id), toInt64(step_no), toInt64(reached), from_prev_times, from_entry_times
	FROM pulse.funnel_daily FINAL
	WHERE site_id = {site_id:UUID} AND date = {date:Date} AND deleted = 0
	SETTINGS do_not_merge_across_partitions_select_final = 1`

// FunnelDailyCHMaxVersionSQL is the highest version any PHYSICAL row of one (site, day) carries —
// live, superseded or a tombstone, hence no FINAL (FINAL hides a tombstoned key entirely, and a
// tombstone's version must be beaten too). 0 for a day with no row.
const FunnelDailyCHMaxVersionSQL = `
	SELECT max(version)
	FROM pulse.funnel_daily
	WHERE site_id = {site_id:UUID} AND date = {date:Date}`

// FunnelDailyCHInsertSQL is every writer's batch insert (rows and tombstones alike).
const FunnelDailyCHInsertSQL = `INSERT INTO pulse.funnel_daily (site_id, funnel_id, date, step_no, reached, from_prev_times, from_entry_times, version, deleted)`

// FunnelDailyCHAnyFunnelSQL lists every (site, funnel) holding ANY physical row — the orphan
// sweep's input. Without FINAL and `deleted = 0`: a funnel whose every row is a tombstone still
// holds rows and must still be found.
const FunnelDailyCHAnyFunnelSQL = `
	SELECT DISTINCT toString(site_id), toString(funnel_id)
	FROM pulse.funnel_daily`

// FunnelDailyCHSitePhysicalCountSQL counts every physical row of a site (a reset of a site with
// none skips the mutation).
const FunnelDailyCHSitePhysicalCountSQL = `SELECT count() FROM pulse.funnel_daily WHERE site_id = {site_id:UUID}`

// FunnelDailyCHCountSiteSQL counts a site's live rows (what a reset reports).
const FunnelDailyCHCountSiteSQL = `
	SELECT count()
	FROM pulse.funnel_daily FINAL
	WHERE site_id = {site_id:UUID} AND deleted = 0
	SETTINGS do_not_merge_across_partitions_select_final = 1`

// FunnelDailyCHDeleteSiteSQL removes every row of one site (an analytics reset). A synchronous
// mutation, the page_daily primitive (PageDailyCHDeleteSiteSQL's doc comment): it needs exactly
// ALTER DELETE, takes the site as a server-side parameter, and returns when the parts are
// rewritten. funnel_daily carries no path or other personal data (migration 209: anonymous counts
// and durations), so a deletion rather than tombstones is about leaving nothing a reset was asked to
// erase, not about personal data.
const FunnelDailyCHDeleteSiteSQL = `ALTER TABLE pulse.funnel_daily DELETE WHERE site_id = {site_id:UUID} SETTINGS mutations_sync = 1`

// FunnelDailyCHDeleteFunnelSQL removes every row of one funnel (a deleted funnel or site, found by
// the orphan sweep). site_id leads the sorting key, so naming it keeps the mutation's scan to the
// site's range.
const FunnelDailyCHDeleteFunnelSQL = `ALTER TABLE pulse.funnel_daily DELETE WHERE site_id = {site_id:UUID} AND funnel_id = {funnel_id:UUID} SETTINGS mutations_sync = 1`

// ─── the writer's model ─────────────────────────────────────────────────────────────────────────

// FunnelDailyCHStep is one (funnel, step) of one day: what the writer computed, or what a store
// holds.
type FunnelDailyCHStep struct {
	FunnelID  string
	StepNo    int
	Reached   int64
	FromPrev  []float64
	FromEntry []float64
}

// FunnelDailyCHFunnelDay is one funnel's computed day as the writer stores it: Steps is step_no
// 1..N for the funnel's CURRENT N steps, in order.
type FunnelDailyCHFunnelDay struct {
	FunnelID string
	Steps    []FunnelDailyCHStep
}

// FunnelDailyCHKey names one (funnel, step) of a day.
type FunnelDailyCHKey struct {
	FunnelID string
	StepNo   int
}

// FunnelDailyCHRef names one funnel the ClickHouse table holds rows for.
type FunnelDailyCHRef struct {
	SiteID   string
	FunnelID string
}

// FunnelDailyCHStepsEqual reports whether two steps hold the same numbers: reached and both sample
// arrays, exact, element by element, in order (the retired Postgres upsert's `IS DISTINCT FROM`).
// An empty array and no array are the same thing (a ClickHouse Array is never NULL).
func FunnelDailyCHStepsEqual(a, b FunnelDailyCHStep) bool {
	return a.Reached == b.Reached && floatsEqual(a.FromPrev, b.FromPrev) && floatsEqual(a.FromEntry, b.FromEntry)
}

func floatsEqual(a, b []float64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// FunnelDailyCHDiff returns what makes ClickHouse's live rows for one (site, day) — current, every
// funnel — equal what the writer just computed for the funnels in next:
//
//   - every step of a funnel in next whose numbers differ from current, or that current lacks (an
//     unchanged step is written NOT AT ALL — PULSE-193's unchanged-row guard);
//   - a tombstone for every current step of a funnel in next whose step_no is past that funnel's
//     step count (the prune: a funnel edited down from 5 steps to 3 keeps no step 4 or 5).
//
// A funnel current holds and next does not is left alone: next is the funnels the writer
// processed (ListFunnelsTx's first 100 by name, minus an empty or oversized definition), and a
// deleted funnel's rows go with the orphan sweep. Output is ordered (funnel, step).
func FunnelDailyCHDiff(current []FunnelDailyCHStep, next []FunnelDailyCHFunnelDay) (upserts []FunnelDailyCHStep, tombstones []FunnelDailyCHKey) {
	have := make(map[FunnelDailyCHKey]FunnelDailyCHStep, len(current))
	for _, r := range current {
		have[FunnelDailyCHKey{r.FunnelID, r.StepNo}] = r
	}
	stepCount := make(map[string]int, len(next))
	for _, f := range next {
		stepCount[f.FunnelID] = len(f.Steps)
		for _, s := range f.Steps {
			if cur, ok := have[FunnelDailyCHKey{s.FunnelID, s.StepNo}]; ok && FunnelDailyCHStepsEqual(cur, s) {
				continue
			}
			upserts = append(upserts, s)
		}
	}
	for _, r := range current {
		if n, processed := stepCount[r.FunnelID]; processed && r.StepNo > n {
			tombstones = append(tombstones, FunnelDailyCHKey{r.FunnelID, r.StepNo})
		}
	}
	sort.Slice(upserts, func(i, j int) bool {
		if upserts[i].FunnelID != upserts[j].FunnelID {
			return upserts[i].FunnelID < upserts[j].FunnelID
		}
		return upserts[i].StepNo < upserts[j].StepNo
	})
	sort.Slice(tombstones, func(i, j int) bool {
		if tombstones[i].FunnelID != tombstones[j].FunnelID {
			return tombstones[i].FunnelID < tombstones[j].FunnelID
		}
		return tombstones[i].StepNo < tombstones[j].StepNo
	})
	return upserts, tombstones
}

// FunnelDailyCHVersion is the version a write of one (site, day) carries: its read start in
// microseconds on the Postgres clock, raised above maxPhysical (the day's highest physical
// version, FunnelDailyCHMaxVersionSQL) when that is not already newer. Under the day's advisory
// lock this makes every later write of a key outrank every earlier one (this file's header).
func FunnelDailyCHVersion(readStart time.Time, maxPhysical uint64) uint64 {
	var v uint64
	if us := readStart.UnixMicro(); us > 0 {
		v = uint64(us)
	}
	if maxPhysical >= v {
		v = maxPhysical + 1
	}
	return v
}

// ─── the writer seam ──────────────────────────────────────────────────────────────────────────

// FunnelDailyCHWrite is what one day's write changed on ClickHouse.
type FunnelDailyCHWrite struct {
	Upserted   int
	Tombstoned int
}

// FunnelDailyCHWriter writes pulse.funnel_daily. Implemented by internal/analytics/chwriter over the
// ClickHouse WRITE identity (CLICKHOUSE_WRITER_*), which this package cannot import (chwriter imports
// database), and installed at boot (SetFunnelDailyCHWriter).
type FunnelDailyCHWriter interface {
	// WriteFunnelDailyDay makes the live rows of (siteID, day) equal funnels for the funnels it
	// names: it reads the day's live rows and highest version, and inserts FunnelDailyCHDiff's
	// upserts and tombstones at FunnelDailyCHVersion(readStart, …). The caller holds the day's
	// rollup advisory lock. day is the site-local calendar date (its Y-M-D).
	WriteFunnelDailyDay(ctx context.Context, siteID string, day, readStart time.Time, funnels []FunnelDailyCHFunnelDay) (FunnelDailyCHWrite, error)
	// DeleteFunnelDailySite removes every row of siteID and returns how many were live before it.
	DeleteFunnelDailySite(ctx context.Context, siteID string) (int64, error)
	// DeleteFunnelDailyFunnel removes every row of one funnel.
	DeleteFunnelDailyFunnel(ctx context.Context, siteID, funnelID string) error
	// FunnelDailyFunnels returns every (site, funnel) holding any physical row.
	FunnelDailyFunnels(ctx context.Context) ([]FunnelDailyCHRef, error)
}

var (
	funnelDailyCHWriterMu sync.RWMutex
	funnelDailyCHWriter   FunnelDailyCHWriter
)

// SetFunnelDailyCHWriter installs the ClickHouse funnel_daily writer (cmd/server at boot). nil
// uninstalls: there is then no funnel_daily store, and the funnels rollup kind fails every day it
// has a funnel to store (WriteFunnelDailyDayCH), so rollup_state confirms none of them and the
// saved-funnel readers compute those days live.
func SetFunnelDailyCHWriter(w FunnelDailyCHWriter) {
	funnelDailyCHWriterMu.Lock()
	funnelDailyCHWriter = w
	funnelDailyCHWriterMu.Unlock()
}

func currentFunnelDailyCHWriter() FunnelDailyCHWriter {
	funnelDailyCHWriterMu.RLock()
	defer funnelDailyCHWriterMu.RUnlock()
	return funnelDailyCHWriter
}

// FunnelDailyCHWriterInstalled reports whether the rollup writer has a funnel_daily store
// (pulse.funnel_daily, its only one).
func FunnelDailyCHWriterInstalled() bool { return currentFunnelDailyCHWriter() != nil }

// ErrFunnelDailyCHUnconfigured is a funnels rollup day with a funnel to store and no funnel_daily
// writer installed (no CLICKHOUSE_WRITER_*: staging, local development, a tool that did not install
// one). pulse.funnel_daily is the only store, so the day fails rather than being stamped computed in
// rollup_state with its rows written nowhere: the readers would then confirm a day nothing holds.
var ErrFunnelDailyCHUnconfigured = errors.New("funnel_daily is a ClickHouse table only and no writer is installed (CLICKHOUSE_WRITER_USERNAME/PASSWORD)")

// WriteFunnelDailyDayCH is one (site, day)'s funnels rollup write (writeFunnelsDay) to
// pulse.funnel_daily, funnel_daily's only store: called inside the writer's transaction, before its
// commit, holding the day's advisory lock. readStart is the transaction's own read start (the
// instant every funnel of the day was read as of). No funnel processed: nothing to store, no round
// trip, whether or not a writer is installed.
//
// 🔴 A FAILURE IS RETURNED, NEVER LOGGED AND DROPPED — and so is a missing writer
// (ErrFunnelDailyCHUnconfigured): the caller fails the day, the transaction rolls back, and
// rollup_state does not move (this file's header on why that order).
func WriteFunnelDailyDayCH(ctx context.Context, siteID string, day, readStart time.Time, funnels []FunnelDailyCHFunnelDay) error {
	if len(funnels) == 0 {
		return nil
	}
	w := currentFunnelDailyCHWriter()
	if w == nil {
		return ErrFunnelDailyCHUnconfigured
	}
	res, err := w.WriteFunnelDailyDay(ctx, siteID, day, readStart, funnels)
	if err != nil {
		metrics.FunnelDailyCHWriteFailures.Inc()
		return fmt.Errorf("funnel_daily clickhouse: %w", err)
	}
	metrics.FunnelDailyCHRowsWritten.WithLabelValues("row").Add(float64(res.Upserted))
	metrics.FunnelDailyCHRowsWritten.WithLabelValues("tombstone").Add(float64(res.Tombstoned))
	return nil
}

// ResetFunnelDailyCH removes every ClickHouse funnel_daily row of siteID — funnel_daily's part of
// an analytics reset (ResetSiteData deletes rollup_state in its transaction; the handler calls this
// after it commits). With no writer installed it does nothing: nothing was written. Until it
// succeeds the readers cannot serve the stale rows anyway: the reset deleted rollup_state, so every
// day is unconfirmed and computed live.
func (c *Client) ResetFunnelDailyCH(ctx context.Context, siteID string) (int64, error) {
	w := currentFunnelDailyCHWriter()
	if w == nil {
		return 0, nil
	}
	n, err := w.DeleteFunnelDailySite(ctx, siteID)
	if err != nil {
		metrics.FunnelDailyCHWriteFailures.Inc()
		return 0, fmt.Errorf("funnel_daily clickhouse reset: %w", err)
	}
	return n, nil
}

// ─── deleted funnels and sites: the orphan sweep ──────────────────────────────────────────────

// FunnelDailyCHSweep is what one orphan sweep did.
type FunnelDailyCHSweep struct {
	// Funnels is how many funnels ClickHouse held rows for; Orphans how many of them Postgres no
	// longer has; Deleted how many of those were removed this pass.
	Funnels, Orphans, Deleted int
}

// SweepFunnelDailyCHOrphans removes the ClickHouse funnel_daily rows of every funnel that no longer
// exists in Postgres — the ClickHouse half of a funnel deletion AND of a site deletion (funnels
// reference sites ON DELETE CASCADE, so a hard-deleted site's funnels go with it), whichever path
// deleted it. SweepPageDailyCHOrphans' doc comment has the reasoning this mirrors:
//
//   - a sweep, not a call per delete path: pulse.funnel_daily has no foreign key (the retired
//     Postgres table went with its funnel and its site through two), is outside CDC and has no
//     TTL, and comparing the stores converges whatever deleted the funnel, including a write that
//     landed after it;
//   - "absent" means no row in `funnels` at all: a soft-deleted site keeps its funnels (and their
//     funnel_daily rows) until the purge, and stays restorable;
//   - ClickHouse is read first, Postgres second and on the PRIMARY: a funnel only gets rows after
//     the writer read it from Postgres, so one Postgres does not know afterwards was deleted;
//   - 🔴 the guard: ClickHouse holding two or more funnels of which Postgres knows NONE is a
//     database mismatch, not deletions — the pass refuses and fails;
//   - a failure is returned and counted (pulse_funnel_daily_ch_write_failures_total, once per failed
//     pass); one failed deletion does not stop the others. No writer installed: a no-op.
func (c *Client) SweepFunnelDailyCHOrphans(ctx context.Context) (res FunnelDailyCHSweep, err error) {
	w := currentFunnelDailyCHWriter()
	if w == nil {
		return res, nil
	}
	defer func() {
		if err != nil {
			metrics.FunnelDailyCHWriteFailures.Inc()
		}
	}()
	refs, err := w.FunnelDailyFunnels(ctx)
	if err != nil {
		return res, fmt.Errorf("funnel_daily clickhouse orphan sweep: list funnels: %w", err)
	}
	res.Funnels = len(refs)
	if len(refs) == 0 {
		return res, nil
	}
	ids := make([]string, len(refs))
	for i, r := range refs {
		ids[i] = r.FunnelID
	}
	known, err := c.existingFunnelIDs(ctx, ids)
	if err != nil {
		return res, fmt.Errorf("funnel_daily clickhouse orphan sweep: read funnels: %w", err)
	}
	orphans, err := funnelDailyCHOrphans(refs, known)
	if err != nil {
		return res, err
	}
	res.Orphans = len(orphans)
	var errs []error
	for _, o := range orphans {
		if derr := w.DeleteFunnelDailyFunnel(ctx, o.SiteID, o.FunnelID); derr != nil {
			errs = append(errs, fmt.Errorf("funnel %s: %w", o.FunnelID, derr))
			continue
		}
		res.Deleted++
		metrics.FunnelDailyCHOrphansDeleted.Inc()
	}
	if len(errs) > 0 {
		return res, fmt.Errorf("funnel_daily clickhouse orphan sweep: %d of %d deletions failed: %w", len(errs), len(orphans), errors.Join(errs...))
	}
	return res, nil
}

// funnelDailyCHOrphans returns the refs whose funnel Postgres does not know, in input order, or an
// error when Postgres knows none of two or more distinct funnels (SweepFunnelDailyCHOrphans' guard).
func funnelDailyCHOrphans(refs []FunnelDailyCHRef, known map[string]bool) ([]FunnelDailyCHRef, error) {
	distinct := map[string]bool{}
	var orphans []FunnelDailyCHRef
	for _, r := range refs {
		distinct[r.FunnelID] = true
		if !known[r.FunnelID] {
			orphans = append(orphans, r)
		}
	}
	knownAny := false
	for id := range distinct {
		if known[id] {
			knownAny = true
			break
		}
	}
	if len(distinct) >= 2 && !knownAny {
		return nil, fmt.Errorf("funnel_daily clickhouse orphan sweep: refusing to delete: Postgres knows none of the %d funnels ClickHouse holds (is this the right database?)", len(distinct))
	}
	return orphans, nil
}

// existingFunnelIDs returns which of ids have a row in `funnels`, on the PRIMARY.
func (c *Client) existingFunnelIDs(ctx context.Context, ids []string) (map[string]bool, error) {
	rows, err := c.primaryDB().QueryContext(ctx, `SELECT id::text FROM funnels WHERE id = ANY($1::uuid[])`, pq.Array(ids))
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

// ─── the readers' seam ────────────────────────────────────────────────────────────────────────

// FunnelRollupCHArm reads one funnel's stored rows on the given site-local days (YYYY-MM-DD) from
// ClickHouse — with their samples (FunnelDailyCHRowsSQL) or counts only (FunnelDailyCHCountsSQL).
// Installed at boot (SetFunnelRollupCHArm).
type FunnelRollupCHArm func(ctx context.Context, siteID, funnelID string, dates []string, samples bool) ([]FunnelDailyStoredRow, error)

var (
	funnelRollupCHArmMu sync.RWMutex
	funnelRollupCHArm   FunnelRollupCHArm
)

// SetFunnelRollupCHArm installs the readers' ClickHouse arm (cmd/server at boot). nil uninstalls.
func SetFunnelRollupCHArm(a FunnelRollupCHArm) {
	funnelRollupCHArmMu.Lock()
	funnelRollupCHArm = a
	funnelRollupCHArmMu.Unlock()
}

func currentFunnelRollupCHArm() FunnelRollupCHArm {
	funnelRollupCHArmMu.RLock()
	defer funnelRollupCHArmMu.RUnlock()
	return funnelRollupCHArm
}

var errFunnelRollupCHUnconfigured = errors.New("funnel_rollup: no ClickHouse arm installed")

// ErrFunnelDailyNotOnPostgres is a stored-day read the router sent to its Postgres leaf:
// CH_READ_FUNNEL_ROLLUP is not on, or no router is installed. funnel_daily is a ClickHouse table
// only since the Postgres table was retired, so there is no Postgres answer to give — never an
// empty one, which would read as a funnel nobody entered. cmd/server refuses the surface anything
// but on while the writer is installed.
var ErrFunnelDailyNotOnPostgres = errors.New("funnel_daily is a ClickHouse table only: CH_READ_FUNNEL_ROLLUP must be on")

// funnelDailyRowsRouted is the saved-funnel readers' ONE read of stored days: ClickHouse's
// pulse.funnel_daily, with CH_READ_FUNNEL_ROLLUP on. Its Postgres leaf is ErrFunnelDailyNotOnPostgres.
//
// 🔑 IT TAGS ITS OWN SURFACE, whatever the caller's ctx carries. The readers are reached through
// GetFunnelStats / GetAllFunnelStats / GetFunnelTrends with a ctx the api layer tagged for the LIVE
// scans (CHFunnelsSurface, or marked ineligible past DASHBOARD_CH_MAX_RANGE). Tagging here means
// every caller of those three, present or future, is routed and counted
// (pulse_analytics_read_total{surface="funnel_rollup"}), so "zero Postgres reads" on this surface is
// a statement about every reader, not only about the callers someone remembered to tag. No request
// shape is ineligible: the stored rows answer any range (no filter applies to them, none is
// imported history).
//
// The read does not wait for the CDC watermark: the table is written by the rollup writer, not the
// stream, and the readers only ask for days rollup_state confirms, which the writer stamps after
// the ClickHouse write landed (ClickHouse first).
func (c *Client) funnelDailyRowsRouted(ctx context.Context, siteID, funnelID string, dates []string, samples bool) ([]FunnelDailyStoredRow, error) {
	ctx = analytics.WithSurface(ctx, CHFunnelRollupSurface)
	return routeRead(ctx,
		func(context.Context) ([]FunnelDailyStoredRow, error) { return nil, ErrFunnelDailyNotOnPostgres },
		func(ctx context.Context) ([]FunnelDailyStoredRow, error) {
			a := currentFunnelRollupCHArm()
			if a == nil {
				return nil, errFunnelRollupCHUnconfigured
			}
			rows, err := a(ctx, siteID, funnelID, dates, samples)
			if err != nil {
				return nil, err
			}
			normalizeFunnelDailyStoredRows(rows, samples)
			sortFunnelDailyStoredRows(rows)
			return rows, nil
		})
}

// normalizeFunnelDailyStoredRows gives the stored rows' sample arrays one shape: non-nil (possibly
// empty) when samples were read and nil when they were not (the driver does not promise which an
// empty array scans to).
func normalizeFunnelDailyStoredRows(rows []FunnelDailyStoredRow, samples bool) {
	for i := range rows {
		if !samples {
			rows[i].FromPrev, rows[i].FromEntry = nil, nil
			continue
		}
		if rows[i].FromPrev == nil {
			rows[i].FromPrev = []float64{}
		}
		if rows[i].FromEntry == nil {
			rows[i].FromEntry = []float64{}
		}
	}
}
