package daystatebench

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/google/uuid"
)

// QueryMeasurement is one (query, thread count) run's numbers, read back from system.query_log
// (the server's own accounting) rather than trusted from Go-side wall-clock alone -- the latter
// is also recorded, as WallMS, because it is what a real request actually waits for.
type QueryMeasurement struct {
	QueryID     string
	MaxThreads  int
	WallMS      float64
	ServerMS    float64 // query_duration_ms from system.query_log
	MemoryUsage uint64
	ReadRows    uint64
	ReadBytes   uint64
	ResultRows  uint64
	Exception   string // non-empty if the query failed server-side
}

// RunMeasurement executes sqlText once under max_threads=maxThreads, with params bound as
// clickhouse.Named values, and reads the server's own accounting back from system.query_log.
// Rows are fully drained (never just the first one), so WallMS/ServerMS reflect the FULL result
// transfer, matching what a real dashboard request pays.
func RunMeasurement(ctx context.Context, conn *sql.Conn, sqlText string, params map[string]any, maxThreads int) (*QueryMeasurement, error) {
	queryID := uuid.NewString()
	settings := clickhouse.Settings{"max_threads": maxThreads}
	qCtx := clickhouse.Context(ctx, clickhouse.WithSettings(settings), clickhouse.WithQueryID(queryID))

	args := make([]any, 0, len(params))
	for k, v := range params {
		args = append(args, clickhouse.Named(k, v))
	}

	start := time.Now()
	rows, err := conn.QueryContext(qCtx, sqlText, args...)
	m := &QueryMeasurement{QueryID: queryID, MaxThreads: maxThreads}
	if err != nil {
		m.Exception = err.Error()
		m.WallMS = float64(time.Since(start).Microseconds()) / 1000.0
		return m, nil //nolint:nilerr -- a server-side exception is a reportable measurement, not a Go error
	}
	var n uint64
	for rows.Next() {
		n++
	}
	rowsErr := rows.Err()
	closeErr := rows.Close()
	m.WallMS = float64(time.Since(start).Microseconds()) / 1000.0
	m.ResultRows = n
	if rowsErr != nil {
		m.Exception = rowsErr.Error()
	} else if closeErr != nil {
		m.Exception = closeErr.Error()
	}

	if err := flushAndReadQueryLog(ctx, conn, queryID, m); err != nil {
		return m, fmt.Errorf("daystatebench: read query_log for %s: %w", queryID, err)
	}
	return m, nil
}

// flushAndReadQueryLog forces system.query_log to flush (it is buffered -- a read immediately
// after a query can otherwise race an empty result) and reads back the QueryFinish row for
// queryID.
func flushAndReadQueryLog(ctx context.Context, conn *sql.Conn, queryID string, m *QueryMeasurement) error {
	if _, err := conn.ExecContext(ctx, "SYSTEM FLUSH LOGS"); err != nil {
		return err
	}
	row := conn.QueryRowContext(ctx, `
		SELECT query_duration_ms, memory_usage, read_rows, read_bytes, exception
		FROM system.query_log
		WHERE query_id = {qid:String} AND type = 'QueryFinish'
		ORDER BY event_time_microseconds DESC
		LIMIT 1`, clickhouse.Named("qid", queryID))
	var exc string
	if err := row.Scan(&m.ServerMS, &m.MemoryUsage, &m.ReadRows, &m.ReadBytes, &exc); err != nil {
		if err == sql.ErrNoRows {
			// The query may have failed server-side (ExceptionWhileProcessing) -- that row type
			// still carries query_duration_ms/exception, so fall back to it rather than leaving
			// the measurement empty.
			row2 := conn.QueryRowContext(ctx, `
				SELECT query_duration_ms, memory_usage, read_rows, read_bytes, exception
				FROM system.query_log
				WHERE query_id = {qid:String} AND type != 'QueryStart'
				ORDER BY event_time_microseconds DESC
				LIMIT 1`, clickhouse.Named("qid", queryID))
			if err2 := row2.Scan(&m.ServerMS, &m.MemoryUsage, &m.ReadRows, &m.ReadBytes, &exc); err2 != nil {
				return err2
			}
		} else {
			return err
		}
	}
	if exc != "" {
		m.Exception = exc
	}
	return nil
}

// PlanningProxyParams returns params that match NOTHING in the fixture (a UUID no visit was
// ever tagged with, a date range outside the fixture's own days) -- primary-key pruning on
// (site_id, day, ...) then skips virtually every granule, so the measured time approximates
// parse+plan+scheduling overhead with execution cost driven to ~0, the same empty-table
// technique the design's own §5.5 describes using to isolate planning cost from row count.
// NOT a precise ProfileEvents breakdown (the design's own §5.5 open item) -- a proxy, reported
// as one.
func PlanningProxyParams(start, end time.Time) map[string]any {
	return map[string]any{
		"site_id": "00000000-0000-0000-0000-000000000000",
		"start":   start.AddDate(-5, 0, 0).Format("2006-01-02"),
		"end":     end.AddDate(-5, 0, 0).Format("2006-01-02"),
	}
}
