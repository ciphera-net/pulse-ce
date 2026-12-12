// Package chdeadline keeps a context's deadline inside a ClickHouse settings profile's
// max_execution_time ceiling before the context reaches clickhouse-go.
//
// 🔴 WHY THIS EXISTS. clickhouse-go turns a context deadline into a query setting: with more than one
// second left it sends max_execution_time = int(remaining seconds + 5) with every statement
// (vendor/github.com/ClickHouse/clickhouse-go/v2/context.go, queryOptions). A profile that caps
// max_execution_time refuses a larger value before the statement runs ("Setting max_execution_time
// shouldn't be greater than 180"), so a caller with a generous deadline fails every statement,
// however small. Measured on production 10-10-2026: the legacy aggregator's 5-minute worker
// context made every page_daily write as pulse_backend_writer (MAX 180) fail the moment the writer
// was switched on. chdash solves the same problem for the dashboard user (clampedExecutionCtx,
// MAX 60); this is the writers' copy, and the day-state builder's (DaystateCeiling).
package chdeadline

import (
	"context"
	"time"
)

// DriverBuffer is what clickhouse-go adds to the remaining time when it derives max_execution_time.
const DriverBuffer = 5 * time.Second

// WriterCeiling is pulse_backend_writer's max_execution_time constraint (MAX 180 in its profile,
// Infra/Kubernetes/workloads/clickhouse/clickhouse.yaml), and pulse_ingest's: the ingest identity's
// profile carries the same MAX 180, which the engagement key lookup (ingestch.LookupEventKeys) is
// clamped to.
const WriterCeiling = 180 * time.Second

// DaystateCeiling is pulse_daystate's max_execution_time constraint (MAX 180 in its profile, the
// per-day state builder's identity, same file). Measured on production from 10-10-2026 15:45 UTC:
// the builder's orphan pass runs under a 5-minute deadline, and every pass failed at its first
// statement with "Setting max_execution_time shouldn't be greater than 180".
const DaystateCeiling = 180 * time.Second

// Within returns ctx unchanged when it has no deadline or its deadline is close enough that the
// driver's derived max_execution_time stays at or under ceiling; otherwise a child context ending
// ceiling − DriverBuffer from now, so the driver sends at most int(ceiling) seconds. It never extends
// a deadline. The cancel func must be called (a no-op for an unchanged ctx). Clamp at the start of a
// method that runs its statements to completion — not around PrepareBatch alone, whose batch keeps
// the context for its later Send.
func Within(ctx context.Context, ceiling time.Duration) (context.Context, context.CancelFunc) {
	window := ceiling - DriverBuffer
	deadline, ok := ctx.Deadline()
	if !ok || time.Until(deadline) <= window {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, window)
}
