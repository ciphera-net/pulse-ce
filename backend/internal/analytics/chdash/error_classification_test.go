package chdash

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
)

// synthOpError stands in for a real dial failure without touching the network — *net.OpError is
// what every measured dial-refused/dial-timeout case actually was (see ClassifyError's own doc
// comment); constructing one directly keeps these tests fast and deterministic.
func synthOpError(timeout bool) error {
	return &net.OpError{Op: "dial", Net: "tcp", Err: synthTimeoutErr(timeout)}
}

type synthTimeoutErr bool

func (e synthTimeoutErr) Error() string   { return "synthetic dial error" }
func (e synthTimeoutErr) Timeout() bool   { return bool(e) }
func (e synthTimeoutErr) Temporary() bool { return bool(e) }

func TestIsConnectionError(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"dial refused (*net.OpError, Timeout=false) — measured shape", synthOpError(false), true},
		{"dial timeout to a blackholed address (*net.OpError, Timeout=true) — measured shape", synthOpError(true), true},
		{"wrapped net.OpError", fmt.Errorf("chdash: acquire connection: %w", synthOpError(false)), true},
		{"io.EOF", io.EOF, true},
		{"io.ErrUnexpectedEOF", io.ErrUnexpectedEOF, true},
		{"sql.ErrConnDone", sql.ErrConnDone, true},
		{"clickhouse pool acquire-timeout sentinel", clickhouse.ErrAcquireConnTimeout, true},
		{"clickhouse pool no-address sentinel", clickhouse.ErrAcquireConnNoAddress, true},
		{"clickhouse pool closed sentinel", clickhouse.ErrConnectionClosed, true},
		// 🔴 The order-sensitive case: context.DeadlineExceeded implements net.Error itself
		// (Timeout() == true) — measured directly (a bare ctx-deadline query returned exactly
		// this type). Without excluding it FIRST, an ordinary Go-side request timeout while
		// ClickHouse was still working would misclassify as "unavailable".
		{"bare context.DeadlineExceeded must NOT be a connection error", context.DeadlineExceeded, false},
		{"bare context.Canceled must NOT be a connection error", context.Canceled, false},
		{"wrapped context.DeadlineExceeded must NOT be a connection error", fmt.Errorf("chdash: query: %w", context.DeadlineExceeded), false},
		// A typed server exception means the TCP connection worked — never a transport failure,
		// regardless of which code it carries.
		{"a *clickhouse.Exception must NOT be a connection error", &clickhouse.Exception{Code: chCodeMemoryLimitExceeded}, false},
		{"ErrWatermarkStale must NOT be a connection error", ErrWatermarkStale, false},
		{"an ordinary unrelated error", errors.New("something else"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsConnectionError(tc.err); got != tc.want {
				t.Errorf("IsConnectionError(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

func TestClassifyError(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want ErrorClass
	}{
		{"nil", nil, ""},
		{"too many rows", ErrTooManyRows, ErrorClassTooManyRows},
		{"wrapped too many rows (the real shape checkRowGuard returns)", fmt.Errorf("chdash: estimated %d rows in range exceeds the %d-row cap (DASHBOARD_CH_MAX_ROWS): %w", 1_110_000, 750_000, ErrTooManyRows), ErrorClassTooManyRows},
		{"stale watermark", ErrWatermarkStale, ErrorClassStaleWatermark},
		{"wrapped stale watermark", fmt.Errorf("chdash: %w", ErrWatermarkStale), ErrorClassStaleWatermark},
		{"dial refused", synthOpError(false), ErrorClassUnavailable},
		{"dial timeout (blackhole)", synthOpError(true), ErrorClassUnavailable},
		{"bare context.DeadlineExceeded (go-side request budget)", context.DeadlineExceeded, ErrorClassTimeout},
		{"MEMORY_LIMIT_EXCEEDED (241) — measured", &clickhouse.Exception{Code: chCodeMemoryLimitExceeded}, ErrorClassMemoryLimit},
		{"TIMEOUT_EXCEEDED (159) — measured", &clickhouse.Exception{Code: chCodeTimeoutExceeded}, ErrorClassTimeout},
		{"TOO_MANY_SIMULTANEOUS_QUERIES (202) — measured", &clickhouse.Exception{Code: chCodeTooManySimultaneousQueries}, ErrorClassBusy},
		{"SETTING_CONSTRAINT_VIOLATION (452) — measured", &clickhouse.Exception{Code: chCodeSettingConstraintViolation}, ErrorClassConfig},
		{"READONLY (164) — measured", &clickhouse.Exception{Code: chCodeReadonly}, ErrorClassConfig},
		{"ACCESS_DENIED (497) — measured", &clickhouse.Exception{Code: chCodeAccessDenied}, ErrorClassConfig},
		{"AUTHENTICATION_FAILED (516) — measured (covers both wrong password and unknown user)", &clickhouse.Exception{Code: chCodeAuthenticationFailed}, ErrorClassConfig},
		{"an unrecognized exception code falls to the catch-all", &clickhouse.Exception{Code: 999999}, ErrorClassOther},
		{"an ordinary unrelated error falls to the catch-all", errors.New("boom"), ErrorClassOther},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClassifyError(tc.err); got != tc.want {
				t.Errorf("ClassifyError(%v) = %q, want %q", tc.err, got, tc.want)
			}
		})
	}
}

func TestChMaxExecutionTimeSeconds(t *testing.T) {
	for _, tc := range []struct {
		name  string
		mkCtx func() context.Context
		want  int64
	}{
		{"no deadline at all", func() context.Context { return context.Background() }, 0},
		{"already past its deadline", func() context.Context {
			ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
			t.Cleanup(cancel)
			return ctx
		}, 0},
		{"500ms remaining — ceil'd up and floored to 1", func() context.Context {
			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			t.Cleanup(cancel)
			return ctx
		}, 1},
		{"30.4s remaining — ceil's to 31", func() context.Context {
			ctx, cancel := context.WithTimeout(context.Background(), 30400*time.Millisecond)
			t.Cleanup(cancel)
			return ctx
		}, 31},
		{"65s remaining — clamped to the 60s server ceiling", func() context.Context {
			ctx, cancel := context.WithTimeout(context.Background(), 65*time.Second)
			t.Cleanup(cancel)
			return ctx
		}, 60},
		{"exactly 60s remaining — allowed, not reduced", func() context.Context {
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			t.Cleanup(cancel)
			return ctx
		}, 60},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := chMaxExecutionTimeSeconds(tc.mkCtx())
			if got != tc.want {
				t.Errorf("chMaxExecutionTimeSeconds() = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestAppendMaxExecutionTime(t *testing.T) {
	t.Run("statement with no existing SETTINGS clause gets one added", func(t *testing.T) {
		stmt := "CREATE TEMPORARY TABLE ch_marks_narrow AS\nSELECT 1\nFROM ch_marks"
		got := appendMaxExecutionTime(stmt, 30)
		want := stmt + "\nSETTINGS max_execution_time = 30"
		if got != want {
			t.Errorf("appendMaxExecutionTime:\ngot  %q\nwant %q", got, want)
		}
	})

	t.Run("statement with an existing trailing SETTINGS clause gets the setting appended to it, not a second clause", func(t *testing.T) {
		// The exact shape buildCHMarksSQL (today_single_pass_ch_sql.go) produces.
		stmt := "CREATE TEMPORARY TABLE ch_marks AS\nWITH ev AS (...)\nSELECT * FROM marks\nSETTINGS do_not_merge_across_partitions_select_final = 1"
		got := appendMaxExecutionTime(stmt, 45)
		want := stmt + ", max_execution_time = 45"
		if got != want {
			t.Errorf("appendMaxExecutionTime:\ngot  %q\nwant %q", got, want)
		}
		// A second, independent "SETTINGS" keyword is a ClickHouse syntax error — guard against
		// ever regressing to emitting one.
		count := 0
		for i := 0; i+len("SETTINGS") <= len(got); i++ {
			if got[i:i+len("SETTINGS")] == "SETTINGS" {
				count++
			}
		}
		if count != 1 {
			t.Errorf("appendMaxExecutionTime produced %d occurrences of SETTINGS, want exactly 1 (a second clause is a ClickHouse syntax error): %q", count, got)
		}
	})
}

// TestAppendMaxExecutionTimeIgnoresANestedSettingsClause pins the join-mode failure of 11-10-2026:
// chevents.Source(Join) renders a subquery carrying its own SETTINGS clause, and the old regex took
// it for the statement's trailing one, so `, max_execution_time = N` was glued onto the outer
// statement's last clause (code 62 after a GROUP BY list, code 47 inside an IN list).
func TestAppendMaxExecutionTimeIgnoresANestedSettingsClause(t *testing.T) {
	joinSource := "(SELECT _ce_row.* FROM (SELECT * FROM pulse.events FINAL) AS _ce_row\n\t\t\tLEFT JOIN (SELECT site_id FROM pulse.event_engagement FINAL) AS _ce_eng\n\t\t\tON _ce_eng.site_id = _ce_row.site_id\n\t\t\tSETTINGS join_algorithm = 'full_sorting_merge')"
	for _, tc := range []struct {
		name, stmt string
		extends    bool
	}{
		{"nested SETTINGS only (the cerberus eval shape)", "SELECT site_id, session_id FROM " + joinSource + " WHERE _deleted = 0 GROUP BY site_id, session_id", false},
		{"nested SETTINGS inside a CTE", "WITH cand AS (SELECT 1 FROM " + joinSource + ") SELECT * FROM cand WHERE x IN (SELECT y FROM cand)", false},
		{"nested AND top-level SETTINGS", "CREATE TEMPORARY TABLE ch_marks AS SELECT * FROM " + joinSource + " SETTINGS do_not_merge_across_partitions_select_final = 1", true},
		{"SETTINGS inside a string literal", "SELECT 'x SETTINGS y = 1' AS s FROM t", false},
		{"SETTINGS inside an escaped string literal", `SELECT 'it\'s SETTINGS a = 1' AS s FROM t`, false},
		{"SETTINGS inside a line comment", "SELECT 1 -- SETTINGS a = 1\nFROM t", false},
		{"SETTINGS inside a block comment", "SELECT 1 /* SETTINGS a = 1 */ FROM t", false},
		{"SETTINGS in an earlier UNION branch", "SELECT 1 SETTINGS a = 1 UNION ALL SELECT 2", false},
		{"lower-case top-level settings", "select 1 from t settings a = 1", true},
		{"a column merely named like the keyword", "SELECT settings_id FROM t", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := appendMaxExecutionTime(tc.stmt, 50)
			want := tc.stmt + "\nSETTINGS max_execution_time = 50"
			if tc.extends {
				want = tc.stmt + ", max_execution_time = 50"
			}
			if got != want {
				t.Errorf("appendMaxExecutionTime:\ngot  %q\nwant %q", got, want)
			}
		})
	}
}
