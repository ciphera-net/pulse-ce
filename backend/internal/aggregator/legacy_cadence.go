package aggregator

// PR-3 (L4, an internal note §5/§6, D3 approved
// 04-10-2026): the legacy daily aggregator's closed-day throttle. Before this, every cycle
// (~2 minutes) rewrote today, yesterday AND the day before, back to back, for every discovered
// site — one of the two loops the audit found driving postgres-main's data volume to saturation
// (§2.2-§2.3). This file holds the throttle's decision (legacyAggregatorDuePolicy), its
// application to one cycle's job list (filterDueJobs), and the persisted state it reads and
// writes (migrations/224_legacy_aggregator_state.sql) — the same shape as rollupDuePolicy and
// loadRollupStates (rollup_writer.go), kept deliberately separate from that file: this package's
// two writers should be able to change their own cadence without touching each other's code.
//
// WHAT STAYS THE SAME: today is unconditionally due every cycle, exactly as before this change —
// the unchanged-row guard (PULSE-213) is what already keeps an UNCHANGED today row cheap, and
// today is read live by every dashboard anyway (no reader ever served an open day from a rollup;
// the rollup read arms are retired, PUL-17 Phase 2), so there is no freshness bound to relax there.
//
// WHAT CHANGES: a CLOSED day (not today) is rewritten at most every legacyClosedDayInterval —
// UNLESS this cycle's self-heal flagged it (aggregationJob.isHeal, set in buildJobs from
// convictionChangedSpans), in which case it is due until its last write comfortably postdates the
// NEWEST conviction that implicates it (legacyHealCommitMargin below). D3's freshness bound
// ("yesterday's daily_stats/page_daily up to 30 min stale") is approved (see the header comment
// above); a conviction correction is never PERMANENTLY subject to it.
//
// 🔴 MEASURED 04-10-2026, THE REASON THIS FILE'S HEAL RULE CHANGED AGAIN (audit's production
// capture, 21:32-21:57 UTC): "due regardless of how recently it was last written" — this file's
// own original wording — made EVERY heal day due on EVERY cycle for up to selfHealLookback (48h)
// after the conviction that flagged it, because convictionChangedSpans keeps re-finding the same
// decision inside its lookback window whether or not it has already been incorporated. A
// steady-state cycle logged `selfHealDays=166` against `succeeded=193`: 86% of every site-day
// this package rewrote was a HEAL day, not the 3-day rolling window — see selfheal.go's own
// comment on `add`/healDecidedAt for the full figure and the fix.
//
// 🔴 CORRECTED (same-day review of the margin fix above): clearing legacyHealCommitMargin does
// NOT make a heal day go quiet — it only stops RULE 3 (below) from forcing it due. Rule 2, the
// ordinary legacyClosedDayInterval check, is unconditional and applies to a margin-cleared heal
// day exactly as it applies to any other closed day, and `isHeal` stays true for the WHOLE
// selfHealLookback (48h) window (convictionChangedSpans keeps re-deriving the same span). Because
// every write inside one cycle stamps legacy_aggregator_state.computed_at at essentially the same
// instant (markLegacyAggregatorWritten), a backlog the size the 04-10 measurement found (166
// site-days) does not become 166 independent, staggered rewrites — it becomes a SYNCHRONIZED,
// full-backlog burst roughly every legacyClosedDayInterval for as long as it stays inside
// selfHealLookback: the same shape the margin fix exists to retire, just at roughly 1/15th the
// frequency. legacyHealJitter below exists to desynchronize that cohort — see its own doc
// comment — rather than let the fix convert "due every ~1-2 minutes" into "due, in full, every
// ~30 minutes".

import (
	"context"
	"database/sql"
	"hash/fnv"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/lib/pq"
)

// legacyClosedDayInterval is how stale a closed day's last-written time may be before the
// legacy aggregator rewrites it again. Chosen to match rollupClosedDayInterval
// (rollup_writer.go) VALUE for VALUE — "the same rule the rollups use" (audit §5 L4) — but kept
// as this package's OWN constant rather than a shared reference, so the two writers' cadences
// can be retuned independently without one change silently moving the other's behaviour.
const legacyClosedDayInterval = 30 * time.Minute

// legacyHealCommitMargin closes a race between a conviction's OWN decided_at (stamped at its
// deciding transaction's START, Postgres's standard `now()`/DEFAULT semantics — see
// migrations/122_cerberus_ledger_and_tombstones.sql: `decided_at TIMESTAMPTZ NOT NULL DEFAULT
// NOW()`, never set explicitly by any writer) and that transaction's COMMIT, which is what
// actually makes the conviction visible to another connection.
//
// THE RACE. A legacy-aggregator write whose reads run AFTER a conviction's transaction has
// STARTED but BEFORE it has COMMITTED reads the pre-conviction snapshot — correct, under READ
// COMMITTED, for the instant it ran — while decided_at is pinned to the deciding transaction's
// START. `legacy_aggregator_state.computed_at` is the write's own READ START (the database clock
// at the start of aggregateSite's daily_stats transaction, before its first events read; see
// markLegacyAggregatorWritten), so the only window is the deciding transaction's own
// start-to-commit time: a conviction that commits after the write's reads has a decided_at no
// earlier than computed_at minus that window. (The first version stamped NOW() AFTER both writes,
// which stretched the window to the whole pipeline's duration.) A naive
// `computed_at > decided_at` comparison would then read that write as "already incorporates the
// conviction" when it does not — and nothing short of a LATER conviction landing on the same day
// would ever re-trigger it, because convictionChangedSpans keeps re-deriving the SAME decided_at
// for the next 48h and the guard would keep agreeing it is already satisfied.
//
// SIZING THE MARGIN AGAINST THE WRITERS THAT CAN ACTUALLY RACE THIS. Every function that inserts
// into `cerberus_decisions` wraps its WHOLE transaction (BeginTx through Commit) in a single
// `withTimeout` context, so a successful commit is bounded by that context's own deadline, not
// just by Postgres's pool-wide 15s `statement_timeout`:
//
//   - markConvicted, ClearConviction (internal/database/mark_convicted.go), RestoreFromQuarantine
//     and the reconciliation rebuttal (RebutMarkedSessions, via releaseMarkedScope;
//     internal/database/quarantine.go) — every one that can write a FRESH decided_at for a
//     quarantine, a release, a rebuttal or a restore — all use MediumQueryTimeout (8s).
//   - moveToQuarantineByDeleting (CERBERUS_MARK_DONT_DELETE=false) writes NO cerberus_decisions row
//     at all, so it never reaches the self-heal; its drift is the daily-stats drift CronJob's job
//     (selfheal.go's TestMoveStoragePathIsInvisibleToTheSelfHeal is the tripwire).
//   - RecordShadowDecision (internal/database/population.go, the population sweep's own ledger
//     write) uses FastQueryTimeout (3s) and is a single autocommit statement, so its own
//     decided_at and its own commit are the SAME instant — it cannot race this at all.
//
// So 8 seconds is the longest any cerberus_decisions-writing transaction in this codebase may
// legally stay open between its decided_at and its COMMIT before Go's own context cancels it.
// legacyHealCommitMargin is set to 5 MINUTES — roughly 37x that worst case — rather than tuned
// down to it, because the cost of being generous is small and bounded (a handful of extra,
// idempotent re-checks of the SAME heal day across the next few ~2-minute cycles, per
// legacyAggregatorDuePolicy's own worked example) while the cost of being wrong in the other
// direction is a conviction correction silently lost for up to 48 hours. A margin this far above
// the measured worst case also absorbs clock-skew-shaped surprises (a connection pool hand-off, a
// GC pause mid-transaction) that 8s alone does not account for.
const legacyHealCommitMargin = 5 * time.Minute

// legacyHealJitterSpread bounds how far a HEAL-FLAGGED (site, date) row's re-due time, once
// legacyHealCommitMargin has cleared, is pushed past the ordinary legacyClosedDayInterval.
//
// WHY THIS EXISTS (04-10-2026, same-day review of the margin fix above). Once a heal day's write
// clears legacyHealCommitMargin, rule 3 stops forcing it due and it falls back to rule 2 — the
// SAME unconditional legacyClosedDayInterval every other closed day uses. That is fine for one
// day in isolation, but `isHeal` stays true for the whole selfHealLookback (48h) window, and
// every write inside one cycle lands at essentially the same instant (markLegacyAggregatorWritten
// stamps NOW() per write, and one cycle's writes all happen within that cycle's own short
// duration). So the measured ~166-site-day heal backlog (selfheal.go's own comment) does not go
// quiet once the margin clears — it comes due again TOGETHER, roughly every
// legacyClosedDayInterval, for as long as it stays inside selfHealLookback: the exact
// synchronized-burst shape the margin fix exists to retire, just at a fraction of the frequency.
// A deterministic per-(site, date) jitter spreads that cohort's re-due times across a window
// instead of letting every row written in the same cycle come due again in the same cycle.
//
// Applied ONLY to heal-flagged jobs (legacyAggregatorDuePolicy below): an ordinary, non-heal
// closed day is added to the job list once by the rolling window and does not exhibit this
// synchronized-cohort shape on anything like the same scale, and D3's own "up to 30 minutes
// stale" bound is stated for that ordinary case — widening it for EVERY closed day would be a
// silent, undocumented regression of a promise nobody asked to revisit. A HEALED day's staleness
// bound was never pinned to exactly 30 minutes in the first place: D3 promises only that a
// correction is never PERMANENTLY delayed, which a bounded
// `legacyClosedDayInterval + [0, legacyHealJitterSpread)` still satisfies.
//
// 15 minutes, against a 1-minute production cycle interval (cmd/server/main.go): large enough to
// spread a same-cycle write cohort across roughly 15 of this package's own cycles — the measured
// 166-day backlog lands at something like a dozen or so re-dues per cycle on average rather than
// all 166 at once — while keeping the resulting worst-case heal staleness (45 minutes) the same
// order of magnitude as D3's own bound rather than a multiple of it. Watch `aggregation cycle
// completed`'s selfHealDays/succeeded/duration fields after rollout for the expected
// smoothed-but-still-periodic pattern; a return to one dominant spike every legacyClosedDayInterval
// sharp enough to matter would mean this spread needs widening.
const legacyHealJitterSpread = 15 * time.Minute

// legacyHealJitter derives a deterministic, STABLE per-(site, date) jitter in
// [0, legacyHealJitterSpread) from an FNV-1a hash of the key. Deterministic rather than random so
// the SAME site-day's due time does not itself jitter from cycle to cycle (which would just move
// the synchronization problem to "which cycle", not solve it) — only DIFFERENT site-days land on
// different offsets, which is what spreads a cohort apart. Pure and DB-free, like every other
// cadence decision in this file.
func legacyHealJitter(siteID, date string) time.Duration {
	h := fnv.New32a()
	_, _ = h.Write([]byte(siteID))
	_, _ = h.Write([]byte{'|'})
	_, _ = h.Write([]byte(date))
	spreadSeconds := int64(legacyHealJitterSpread / time.Second)
	return time.Duration(int64(h.Sum32())%spreadSeconds) * time.Second
}

// legacyAggregatorDuePolicy is PR-3's due-ness test for ONE legacy-aggregator (site, date) job,
// given the cycle's own clock — pure and DB-free, mirroring rollupDuePolicy's shape
// (rollup_writer.go) so the two throttles read the same way and are unit-testable the same way
// (an injected `now`, a fabricated last-write time, no SQL).
//
// lastWrite is the (site, date) row's legacy_aggregator_state.computed_at, or an invalid
// sql.NullTime when no row exists yet (never written — always due, matching rollup_state's own
// "NULL computed_at means never written" convention, migration 207's comment).
//
// healDecidedAt is the day's own aggregationJob.healDecidedAt (buildJobs, selfheal.go) — the
// latest cerberus_decisions.decided_at over every conviction-changed span covering this day. It
// is meaningless (and ignored) when isHeal is false.
//
// healJitter is this (site, date)'s own legacyHealJitter(siteID, date) — meaningless (and
// ignored) when isHeal is false, and always 0 for every call that is not heal-flagged in the
// test suite below, so none of that suite's exact-boundary assertions move.
//
// 🔴 PR-3, L4 (margin fix, 04-10-2026): isHeal no longer forces due=true unconditionally. The
// rule is now the OR of three independent reasons, each sufficient on its own:
//
//  1. isToday — unchanged from the behaviour before this file existed.
//  2. the ordinary closed-day interval has elapsed — legacyClosedDayInterval for a non-heal
//     closed day, legacyClosedDayInterval+healJitter for a heal-flagged one (legacyHealJitter's
//     own doc comment has the synchronized-burst reason the jitter exists at all). Applies to
//     EVERY closed day, heal-flagged or not, so a heal day whose write is also just plain old is
//     due by this rule regardless of the margin check below.
//  3. isHeal AND lastWrite does not yet comfortably postdate healDecidedAt
//     (legacyHealCommitMargin) — a heal day whose last write might still predate the conviction's
//     COMMIT (see legacyHealCommitMargin's own doc comment) stays due until a write lands safely
//     past that margin. 🔴 Clearing the margin does NOT mean the day goes quiet: it only stops
//     THIS rule from forcing it due — rule 2 above still applies on its own clock, since `isHeal`
//     stays true for the rest of selfHealLookback. A margin-cleared heal day becomes due again
//     either when a NEWER conviction lands (this rule, again) or when
//     legacyClosedDayInterval+healJitter elapses since its last write (rule 2) — whichever comes
//     first.
func legacyAggregatorDuePolicy(now time.Time, lastWrite sql.NullTime, isToday, isHeal bool, healDecidedAt time.Time, healJitter time.Duration) bool {
	if isToday {
		return true
	}
	if !lastWrite.Valid {
		return true
	}
	closedDayThreshold := legacyClosedDayInterval
	if isHeal {
		closedDayThreshold += healJitter
	}
	if now.Sub(lastWrite.Time) >= closedDayThreshold {
		return true
	}
	if isHeal && lastWrite.Time.Before(healDecidedAt.Add(legacyHealCommitMargin)) {
		return true
	}
	return false
}

// filterDueJobs applies legacyAggregatorDuePolicy to a cycle's full job list, returning only the
// jobs that are actually due and how many closed-day jobs the throttle held back. Pure and
// DB-free (lastWrite is passed in, already loaded) so cadence decisions are testable with a
// table-driven, injected-clock test independent of buildJobs, siteDiscovery or any SQL.
//
// lastWrite is keyed exactly like legacy_aggregator_state's primary key: siteID+"|"+dayString
// (the same join legacy_aggregator_state's own loader below uses) — a nil map is valid and
// treats every job as never-written (i.e. every closed day is due), which is the safe
// degradation when loading the state table itself failed (aggregate() falls back to this rather
// than skip the cycle's work entirely).
//
// Each heal-flagged job's legacyHealJitter is derived here, from the job's own siteID+dayString,
// rather than being carried on aggregationJob — it is a pure function of a key buildJobs already
// produces, so there is nothing to add to that struct and nothing that can drift between the two.
func filterDueJobs(now time.Time, jobs []aggregationJob, lastWrite map[string]time.Time) (due []aggregationJob, skippedClosedDays int) {
	due = make([]aggregationJob, 0, len(jobs))
	for _, job := range jobs {
		var lw sql.NullTime
		if t, ok := lastWrite[job.siteID+"|"+job.dayString]; ok {
			lw = sql.NullTime{Time: t, Valid: true}
		}
		var jitter time.Duration
		if job.isHeal {
			jitter = legacyHealJitter(job.siteID, job.dayString)
		}
		if legacyAggregatorDuePolicy(now, lw, job.isToday, job.isHeal, job.healDecidedAt, jitter) {
			due = append(due, job)
			continue
		}
		skippedClosedDays++
	}
	return due, skippedClosedDays
}

// loadLegacyAggregatorStates reads legacy_aggregator_state for every given site — ALL of that
// site's rows, not just the 3-day rolling candidates, mirroring loadRollupStates' own reasoning
// (rollup_writer.go: "filtering further in Go is simpler than a composite-key IN-list, and
// rollup_state is small") — legacy_aggregator_state is smaller still, since it carries no `kind`
// dimension. The returned map is keyed siteID+"|"+date (date as Postgres prints a DATE column,
// "2006-01-02"), matching aggregationJob.dayString exactly so filterDueJobs needs no reformatting.
func loadLegacyAggregatorStates(ctx context.Context, db *database.Client, siteIDs []string) (map[string]time.Time, error) {
	out := make(map[string]time.Time)
	if len(siteIDs) == 0 {
		return out, nil
	}
	const query = `
		SELECT site_id, date::text, computed_at
		FROM legacy_aggregator_state
		WHERE site_id = ANY($1) AND computed_at IS NOT NULL`
	rows, err := db.GetDB().QueryContext(ctx, query, pq.Array(siteIDs))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var siteID, date string
		var computedAt time.Time
		if err := rows.Scan(&siteID, &date, &computedAt); err != nil {
			return nil, err
		}
		out[siteID+"|"+date] = computedAt
	}
	return out, rows.Err()
}

// markLegacyAggregatorWritten records that (siteID, date) was just fully written — called from
// aggregateSite only after aggregatePageDaily has succeeded (see the call site; until D2 it also
// waited for the daily_stats upsert), so a failed write never looks like a fresh one to the next
// cycle's throttle. An upsert rather than a plain UPDATE because the row may not exist yet (the first
// time this site-day is ever written) — matching rollup_state's own ON CONFLICT shape.
//
// readStart is the database clock at the START of the write (aggregatePageDaily reads it before
// its first events read; until D2 it was read inside the daily_stats transaction), never NOW() here: a conviction that
// commits during the pipeline must stay "newer than the last write", or the heal rule would treat
// a day as incorporating a conviction its reads never saw. TestLegacyStateStampsTheReadStartNotTheEnd
// pins this.
func markLegacyAggregatorWritten(ctx context.Context, db *database.Client, siteID, date string, readStart time.Time) error {
	_, err := db.GetDB().ExecContext(ctx, `
		INSERT INTO legacy_aggregator_state (site_id, date, computed_at)
		VALUES ($1, $2::date, $3)
		ON CONFLICT (site_id, date) DO UPDATE SET computed_at = EXCLUDED.computed_at`,
		siteID, date, readStart)
	return err
}
