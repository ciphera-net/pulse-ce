package aggregator

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/database"
)

// RollupKindFunnels is the funnels-rollup kind (funnel_daily, migration 209) — registered into
// W's shared kind registry below (PULSE-182 lane contract, integration). writeFunnelsDay already
// matches the registry's RollupKindWriter shape exactly (string siteID), so no adapter is needed.
const RollupKindFunnels RollupKind = "funnels"

func init() {
	RegisterRollupKind(RollupKindFunnels, writeFunnelsDay)
}

// writeFunnelsDay is lane F's per-site-day writer for the PULSE-182 funnels
// rollup (funnel_daily, migration 209). Its shape is the one the lanes
// contract fixes for every rollup kind (lanes-contract.md, "Writer
// integration contract"): a plain function taking a caller-opened
// transaction, run AFTER the shared RollupWriter loop has already taken
// pg_advisory_xact_lock(hashtextextended("pulse:rollup:funnels:<site>:<date>",
// 0)) for this exact (site, date) — this function does not take that lock
// itself and does not read or write rollup_state (WriteKindRollupForDay,
// rollups.go, does both, around this writer, exactly as it does for every
// other registered kind).
//
// dayStart/dayEnd are EXCLUSIVE-upper-bound site-local day bounds — the same
// convention buildRollupTempTables (rollups.go) already uses for the
// dashboard writer, which is also what database.QueryFunnelDayStatsTx's own
// doc requires.
//
// Idempotent: every call makes this (site, day)'s pulse.funnel_daily rows —
// funnel_daily's only store since the Postgres table was retired — equal each
// funnel's CURRENT steps: a changed step is rewritten, an unchanged one costs a
// read and no write (the unchanged-row guard, database.FunnelDailyCHDiff), and
// any step_no beyond the current step count is tombstoned, so a funnel edited
// down from 5 steps to 3 leaves no stale step_no=4/5 row behind.
//
// Resource bounds (setWriterMemoryBounds, statement_timeout) are set LOCAL to this
// transaction by this function itself, reusing the exact constants the
// dashboard writer already measured and justified (rollupWorkMem,
// rollupStatementTimeout, both in rollups.go, same package). Registered at
// integration into the SAME WriteKindRollupForDay loop that sets the
// identical two values before calling any registered kind's writer (rollups.go)
// — setting them again here is a harmless no-op re-assertion of the same SET
// LOCAL values within the same transaction (Postgres has no issue re-setting a
// session parameter to its current value), kept rather than removed so this
// function also stays correct standing alone, e.g. called directly from a test
// against its own bare transaction with no WriteKindRollupForDay wrapper.
func writeFunnelsDay(ctx context.Context, tx *sql.Tx, siteID string, dayStart, dayEnd time.Time) error {
	if err := setWriterMemoryBounds(ctx, tx); err != nil {
		return fmt.Errorf("funnels rollup: set memory bounds: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `SET LOCAL statement_timeout = '`+rollupStatementTimeout+`'`); err != nil {
		return fmt.Errorf("funnels rollup: set statement_timeout: %w", err)
	}

	funnels, err := database.ListFunnelsTx(ctx, tx, siteID)
	if err != nil {
		return fmt.Errorf("funnels rollup: list funnels for site %s: %w", siteID, err)
	}

	date := dayStart.Format("2006-01-02")

	// * PULSE-333 phase 2: readStart is the writer's own database clock, read BEFORE any funnel's
	// * day stats are read, on either engine — the ClickHouse arm (CHFunnelDailySurface) waits
	// * until the CDC watermark reaches this instant EXACTLY (funnels_rollup_ch.go's own doc
	// * comment), the same property page_daily's readStart already established. One instant for
	// * every funnel on this (site, day): they are all part of the SAME write, under the SAME
	// * advisory lock, so they must all observe the SAME "everything before this is visible" cut.
	var readStart time.Time
	if err := tx.QueryRowContext(ctx, `SELECT now()`).Scan(&readStart); err != nil {
		return fmt.Errorf("funnels rollup: read start %s: %w", siteID, err)
	}
	readCtx := analytics.WithSurface(ctx, database.CHFunnelDailySurface)

	// * PUL-97: a definition-tier write (rollup_writer.go, source (c)) rewrites the day for the funnels created
	// * or changed after the day's stamp alone; every other funnel's stored rows are left as they are, which
	// * FunnelDailyCHDiff does for a funnel the write does not carry. Any other write recomputes every funnel.
	scope, scoped := funnelRewriteScope(ctx)

	// * PUL-17 Phase 2: every funnel computed below, as computed, for the write to pulse.funnel_daily.
	chDays := make([]database.FunnelDailyCHFunnelDay, 0, len(funnels))
	// * Migration 239: this write's rollup_state stamp (computed_at) will be readStart — the
	// * transaction's start. A funnel whose steps changed AFTER that instant but BEFORE the list
	// * above was read is written here with its new steps, yet the readers would refuse the day for
	// * it (computed_at < definition_changed_at) — and if the change's dirty mark landed before this
	// * write took its dirty snapshot, nothing would ever rewrite the day, so it would be read live
	// * forever. Such a day is left dirty instead (keepFunnelDayDirty), and the next pass rewrites it
	// * with a later stamp.
	// * Since PUL-97 a funnel edit marks no day dirty and the definition tier would rewrite such a day for that
	// * funnel anyway (its definition_changed_at stays after this stamp); keeping the day dirty is kept as the
	// * belt to that brace, at the cost of one full rewrite in a rare race.
	staleStamp := false
	// * A funnel whose day cannot be computed (a stored pattern ClickHouse refuses, a query over its limits)
	// * no longer stops the others: each failure is logged and the loop goes on, and every funnel computed is
	// * stored below. The day is still failed afterwards, so the transaction rolls back and rollup_state is not
	// * stamped: a stamp would confirm the failed funnel's day to every reader, which would then read its
	// * stored rows, stale or missing (a missing day reads as zero). Unstamped, the day stays due or dirty and
	// * is retried as before, and a day already confirmed by an earlier write serves the others' fresh rows.
	// * The failure is counted on pulse_rollup_write_failures_total, as a failed day always was.
	var failed []error
	for _, funnel := range funnels {
		if scoped && !funnelInRewriteScope(funnel, scope) {
			continue
		}
		if len(funnel.Steps) == 0 {
			// * An empty-step funnel is a valid, if useless, stored
			// * definition (CreateFunnel/UpdateFunnel both refuse zero
			// * steps today, but a historical row or a future relaxation
			// * should not make the writer panic on an empty slice) — it
			// * simply has nothing to roll up for any day.
			continue
		}
		if len(funnel.Steps) > database.MaxFunnelSteps {
			// * Defensive only: create/update already enforce this bound,
			// * so a stored funnel exceeding it would mean that guard was
			// * bypassed — skip rather than fail the whole site's write for
			// * one malformed row, and this is loud enough to notice (every
			// * other funnel on the site still rolls up).
			continue
		}

		day, err := writeOneFunnelDay(readCtx, tx, siteID, funnel, dayStart, dayEnd, date, readStart)
		if err != nil {
			err = fmt.Errorf("funnels rollup: funnel %s site %s day %s: %w", funnel.ID, siteID, date, err)
			if ctx.Err() != nil {
				// * The write itself is ending (shutdown, a lost lock): nothing after this can land.
				return err
			}
			slog.Error("funnels rollup: a funnel's day failed; the site's other funnels are still stored", "error", err,
				"site", siteID, "funnel", funnel.ID, "date", date)
			failed = append(failed, err)
			continue
		}
		chDays = append(chDays, funnelDayForCH(funnel, day))
		if funnel.DefinitionChangedAt.After(readStart) {
			staleStamp = true
		}
	}

	// * PUL-17 Phase 2 — the write (pulse.funnel_daily, the only store), INSIDE this transaction,
	// * BEFORE WriteKindRollupForDay's rollup_state stamp and commit, while
	// * this day's advisory lock is held. A refusal fails the day: the transaction rolls back and
	// * rollup_state does not move, so the readers (which gate on it) never confirm a day ClickHouse
	// * does not hold, and a dirty day stays dirty. database/funnel_daily_ch.go's header has the
	// * ordering argument. ctx, not readCtx: this is a write, not the CH_READ_FUNNEL_DAILY read.
	if err := database.WriteFunnelDailyDayCH(ctx, siteID, dayStart, readStart, chDays); err != nil {
		return fmt.Errorf("funnels rollup: site %s day %s: %w", siteID, date, err)
	}
	if len(failed) > 0 {
		return fmt.Errorf("funnels rollup: site %s day %s: %d of its funnels failed, the day stays unconfirmed: %w",
			siteID, date, len(failed), errors.Join(failed...))
	}
	if staleStamp {
		if err := keepFunnelDayDirty(ctx, tx, siteID, date); err != nil {
			return fmt.Errorf("funnels rollup: site %s day %s: %w", siteID, date, err)
		}
	}
	return nil
}

// keepFunnelDayDirty marks this (site, day)'s funnels rollup_state row dirty at clock_timestamp(),
// inside the write's transaction: a value no dirty snapshot taken earlier in it can equal, so
// finishRollupWrite's compare-and-clear leaves the row dirty (and its computed_at as it was), and the
// next pass rewrites the day. Creates the row when the day has none yet.
func keepFunnelDayDirty(ctx context.Context, tx *sql.Tx, siteID, date string) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO rollup_state (site_id, date, kind, dirty_since)
		VALUES ($1, $2::date, $3, clock_timestamp())
		ON CONFLICT (site_id, date, kind) DO UPDATE SET dirty_since = clock_timestamp()`,
		siteID, date, string(RollupKindFunnels))
	if err != nil {
		return fmt.Errorf("keep the day dirty: %w", err)
	}
	return nil
}

// funnelDayForCH is one funnel's computed day as pulse.funnel_daily stores it: step_no
// 1..len(Steps), the numbers and samples writeOneFunnelDay computed.
func funnelDayForCH(funnel *database.Funnel, day *database.FunnelDayRollup) database.FunnelDailyCHFunnelDay {
	out := database.FunnelDailyCHFunnelDay{FunnelID: funnel.ID, Steps: make([]database.FunnelDailyCHStep, len(funnel.Steps))}
	for i := range funnel.Steps {
		out.Steps[i] = database.FunnelDailyCHStep{
			FunnelID:  funnel.ID,
			StepNo:    i + 1,
			Reached:   int64(day.Reached[i]),
			FromPrev:  orEmptyFloat64(day.FromPrevTimes[i]),
			FromEntry: orEmptyFloat64(day.FromEntryTimes[i]),
		}
	}
	return out
}

// writeOneFunnelDay computes ONE funnel's rollup for ONE site-local day and returns it;
// writeFunnelsDay stores every funnel's day in one write to pulse.funnel_daily (the Postgres
// upsert and prune this function used to run went with the Postgres table). The date argument is
// unused since then; the signature is kept for its callers.
func writeOneFunnelDay(ctx context.Context, tx *sql.Tx, siteID string, funnel *database.Funnel, dayStart, dayEnd time.Time, _ string, readStart time.Time) (*database.FunnelDayRollup, error) {
	// The funnel's own visits are part of what it counts (migration 291): its stored days are counted on them.
	day, err := database.QueryFunnelDayStatsTx(ctx, tx, siteID, funnel.Steps, funnel.VisitFilters(), dayStart, dayEnd, readStart)
	if err != nil {
		return nil, fmt.Errorf("query day stats: %w", err)
	}
	return day, nil
}

// orEmptyFloat64 turns a nil slice into a non-nil, zero-length one — step_no=1
// (the funnel's entry step) has no "previous step" or "entry" transition BY
// DEFINITION, so database.QueryFunnelDayStatsTx leaves its two sample slices as
// the Go zero value (nil). The stored step carries an empty array either way.
func orEmptyFloat64(v []float64) []float64 {
	if v == nil {
		return []float64{}
	}
	return v
}

// funnelRewriteScopeKey carries a definition-tier write's scope (PUL-97) from processDueList to writeFunnelsDay
// through WriteKindRollupForDay, whose signature every rollup kind shares.
type funnelRewriteScopeKey struct{}

// withFunnelRewriteScope asks writeFunnelsDay to recompute only the funnels whose definition changed after since: the
// day's own stamp (rollup_state.computed_at), the instant its stored rows were computed at.
func withFunnelRewriteScope(ctx context.Context, since time.Time) context.Context {
	return context.WithValue(ctx, funnelRewriteScopeKey{}, since)
}

// funnelRewriteScope returns the scope withFunnelRewriteScope set, and whether one is set: none means every funnel.
func funnelRewriteScope(ctx context.Context) (time.Time, bool) {
	since, ok := ctx.Value(funnelRewriteScopeKey{}).(time.Time)
	return since, ok
}

// funnelInRewriteScope reports whether a scoped write recomputes funnel: its steps were created or changed after
// since, so the day's stored rows (computed at since) do not describe them. An unchanged funnel's rows do, and are
// left as they are.
func funnelInRewriteScope(funnel *database.Funnel, since time.Time) bool {
	return funnel.DefinitionChangedAt.After(since)
}
