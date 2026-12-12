package database

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"testing"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
)

// ══════════════════════════════════════════════════════════════════════════
// PULSE-236 — chLegacyPageTimeExpr NULL-semantics regression (ClickHouse≠Postgres on the
// earliest days of a 204-day production range check).
// ══════════════════════════════════════════════════════════════════════════
//
// 🔑 MEASURED (03-10-2026), and load-bearing for why this test is shaped the way it is: on the
// production-pinned ClickHouse tag (25.8.33.6), with its DEFAULT setting, `least()`/`greatest()`
// already IGNORE a NULL argument — ClickHouse PR #65519
// (https://github.com/ClickHouse/ClickHouse/pull/65519) flipped that default in 24.12
// specifically to match Postgres/standard SQL. So the OLD text
// (`least(duration, visible_duration, 1800)`) and the fixed text below evaluate IDENTICALLY
// against a bare container on this engine TODAY — a dashboard-level equivalence test run the
// ordinary way cannot, by itself, tell the two apart on this version, which is consistent with
// how this divergence shipped unnoticed in the first place. The setting that restores the OLD
// (NULL-propagating) behaviour, `least_greatest_legacy_null_behavior`, is a real, queryable
// ClickHouse setting — confirmed at a live 25.8.33.6 prompt:
// `SELECT least(toNullable(450.), CAST(NULL AS Nullable(Float64)), 1800) SETTINGS
// least_greatest_legacy_null_behavior = 1` returns NULL; the same query with `= 0` (the engine's
// own current default) returns 450. So this test forces the setting explicitly on both sides,
// proving the fix is correct under BOTH the current default and the exact legacy mechanism the
// production divergence report names — rather than depending on which one happens to be active
// wherever this suite runs, or on production's actual effective setting, which this repo has no
// visibility into and which someone should separately confirm against the live server
// (`SELECT value FROM system.settings WHERE name = 'least_greatest_legacy_null_behavior'`, or the
// server's own `compatibility` setting — a value carried over from before a staged version
// upgrade is the ordinary way a server ends up on the legacy convention even on a recent tag).
//
// This is not a hypothetical hedge: it is the only way to deterministically reproduce "fails
// without the fix, passes with it" for this specific regression against an engine whose own
// maintainers already changed the relevant default once.

func chNullSemanticsAddr(t *testing.T) string {
	t.Helper()
	addr := os.Getenv("TEST_CLICKHOUSE_ADDR")
	if addr == "" {
		t.Skip("TEST_CLICKHOUSE_ADDR not set; skipping ClickHouse NULL-semantics test")
	}
	return addr
}

func chNullSemanticsConn(t *testing.T) *sql.DB {
	t.Helper()
	db := chdriver.OpenDB(&chdriver.Options{
		Addr: []string{chNullSemanticsAddr(t)},
		Auth: chdriver.Auth{Database: "default", Username: os.Getenv("CLICKHOUSE_TEST_WRITER_USERNAME"), Password: os.Getenv("CLICKHOUSE_TEST_WRITER_PASSWORD")},
	})
	if err := db.Ping(); err != nil {
		t.Fatalf("chNullSemanticsConn: ping: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// chEvalLegacyExpr runs expr (a chLegacyPageTimeExpr()-shaped fragment referencing bare
// `duration`/`visible_duration` columns) over exactly ONE row shaped like the 2,188 production
// rows the audit found (duration NOT NULL, visible_duration NULL — a tracker older than v1.2.0,
// newest 2026-04-28), under the given least_greatest_legacy_null_behavior setting.
func chEvalLegacyExpr(t *testing.T, db *sql.DB, expr string, legacyNullBehavior int) sql.NullFloat64 {
	t.Helper()
	query := fmt.Sprintf(`
		SELECT (%s) AS result
		FROM (SELECT toNullable(450.0) AS duration, CAST(NULL AS Nullable(Float64)) AS visible_duration) t
		SETTINGS least_greatest_legacy_null_behavior = %d`, expr, legacyNullBehavior)
	var got sql.NullFloat64
	if err := db.QueryRowContext(context.Background(), query).Scan(&got); err != nil {
		t.Fatalf("chEvalLegacyExpr: %v (query: %s)", err, query)
	}
	return got
}

// TestCHLegacyPageTimeExprIgnoresNullVisibleDurationLikePostgres is the direct regression:
// chLegacyPageTimeExpr() must agree with Postgres's LegacyPageTimeExpr (LEAST(duration,
// visible_duration, 1800), which IGNORES a NULL visible_duration — Postgres's documented LEAST()
// behaviour) under BOTH ClickHouse NULL conventions for least() — its current default (ignore)
// and the legacy one (propagate) the production divergence was traced to.
//
// Proof this fails without the fix (captured 03-10-2026, by hand-reverting
// chLegacyPageTimeExpr()'s body to the pre-fix
// `"CASE WHEN duration IS NULL THEN NULL ELSE least(duration, visible_duration, 1800) END"` and
// re-running this test):
//
//	--- FAIL: TestCHLegacyPageTimeExprIgnoresNullVisibleDurationLikePostgres
//	    today_single_pass_ch_null_semantics_test.go:100: chLegacyPageTimeExpr() = "CASE WHEN
//	    duration IS NULL THEN NULL ELSE least(duration, visible_duration, 1800) END": no longer
//	    coalesces visible_duration onto duration — the fix for the ClickHouse
//	    least()-propagates-NULL regression (production's 2,188 pre-v1.2.0-tracker rows) appears
//	    to have been reverted
//
// (the string guard below fails first and reports exactly that; disabling it in turn makes the
// legacy=1 iteration fail with "got {0 false}, want 450" — the NULL the old text actually
// produces under the legacy setting.)
func TestCHLegacyPageTimeExprIgnoresNullVisibleDurationLikePostgres(t *testing.T) {
	db := chNullSemanticsConn(t)
	expr := chLegacyPageTimeExpr()

	if !strings.Contains(expr, "coalesce(visible_duration, duration)") {
		t.Fatalf("chLegacyPageTimeExpr() = %q: no longer coalesces visible_duration onto duration — the fix for the ClickHouse least()-propagates-NULL regression (production's 2,188 pre-v1.2.0-tracker rows) appears to have been reverted", expr)
	}

	for _, legacy := range []int{0, 1} {
		got := chEvalLegacyExpr(t, db, expr, legacy)
		if !got.Valid || got.Float64 != 450.0 {
			t.Errorf("chLegacyPageTimeExpr() with least_greatest_legacy_null_behavior=%d: got %+v, want 450 (duration=450, visible_duration=NULL — Postgres's LEAST() ignores the NULL and this must too, under either ClickHouse least() NULL convention)",
				legacy, got)
		}
	}
}

// TestCHPageTimeExprLeastArgumentsAreNeverNullByConstruction documents (and pins) WHY
// chPageTimeExpr()'s own least(coalesce(RowDwell, gap), gap) call needs no equivalent fix: it is
// reached only when the surrounding CASE's WHEN has already proven next_ts IS NOT NULL, which
// makes `gap` (chNextGapExpr(), built from two non-nullable timestamp columns) itself non-NULL —
// so coalesce(RowDwell, gap) can never be NULL either, and least() never receives a NULL argument
// to begin with, regardless of which NULL convention is active. Forcing the legacy setting here
// too, over a row shaped so RowDwell WOULD be NULL (duration NULL, visible_duration NULL, engaged
// NULL) but next_ts is NOT NULL, proves the claim rather than asserting it.
func TestCHPageTimeExprLeastArgumentsAreNeverNullByConstruction(t *testing.T) {
	db := chNullSemanticsConn(t)
	gap := chNextGapExpr()
	rowDwell := chRowDwellExpr()
	// Mirrors chPageTimeExpr()'s own WHEN/THEN arm exactly, over a row with NO beacon at all
	// (duration/visible_duration/engaged_duration all NULL) but a real next_ts 300s later — the
	// shape that would expose a NULL reaching least() if the "gap backfills it" reasoning above
	// were wrong.
	query := fmt.Sprintf(`
		SELECT (least(coalesce(%s, %s), %s)) AS result
		FROM (
			SELECT CAST(NULL AS Nullable(Float64)) AS duration, CAST(NULL AS Nullable(Float64)) AS visible_duration,
				CAST(NULL AS Nullable(Float64)) AS engaged_duration,
				toDateTime64('2026-01-01 10:00:00', 6) AS timestamp,
				toNullable(toDateTime64('2026-01-01 10:05:00', 6)) AS next_ts
		) t
		SETTINGS least_greatest_legacy_null_behavior = 1`, rowDwell, gap, gap)
	var got sql.NullFloat64
	if err := db.QueryRowContext(context.Background(), query).Scan(&got); err != nil {
		t.Fatalf("query: %v (sql: %s)", err, query)
	}
	if !got.Valid || got.Float64 != 300.0 {
		t.Errorf("least(coalesce(RowDwell, gap), gap) with no beacon at all: got %+v, want 300 (the 300s gap) — a NULL here, even under the legacy setting, would mean this arm DOES need the same coalesce fix chLegacyPageTimeExpr() got", got)
	}
}
