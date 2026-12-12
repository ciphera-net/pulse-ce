package database

import (
	"context"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics"
)

// One read snapshot per request (PULSE-308).
//
// Every ClickHouse arm waits for the CDC watermark to pass a snapshot instant before it reads, so
// that a ClickHouse answer never misses a row Postgres had committed when the read began. Each arm
// used to take that instant from its OWN time.Now(), so a handler that runs three arms in series
// (the visitor profile: keys, recency, keyed visits) waited three times, and each wait cost the
// CDC lag at that moment: a 250–700 ms sawtooth, measured 05-10-2026. A small site's /visitors went
// from 35–167 ms on Postgres to 1.9–2.5 s on ClickHouse, almost all of it spent waiting.
//
// The request now takes ONE instant when it arrives (api.ReadSnapshotMiddleware) and every arm reads
// it from the context. The guarantee is unchanged in kind — "everything committed before this
// request began" — and it is the same instant for every arm, so the second and later arms find the
// watermark already past it (chdash.Client's watermark memo) and skip the wait.

// ReadSnapshotGinKey is the key the request middleware ALSO stores the snapshot under in the gin
// context's Keys. Handlers in this codebase pass either c.Request.Context() or the *gin.Context
// itself as their context, and the engine does not set ContextWithFallback, so gin.Context.Value
// consults Keys for STRING keys only and never reaches the request context for a typed one
// (gin v1.12 context.go, Value/hasRequestContext). A typed key alone would be invisible on every
// path that passes `c`.
const ReadSnapshotGinKey = "pulse.read_snapshot_at"

// WithReadSnapshot returns ctx carrying t as the request's read snapshot. A zero t is ignored, so
// a caller can never install "no snapshot" as a snapshot from the distant past (which would make
// every watermark wait succeed at once). The typed key lives in internal/analytics
// (analytics.WithReadSnapshot), so a detector tick in internal/cerberus — which this package
// imports, and which therefore cannot import it back — sets the same snapshot every arm reads.
func WithReadSnapshot(ctx context.Context, t time.Time) context.Context {
	return analytics.WithReadSnapshot(ctx, t)
}

// ReadSnapshotAt is the instant a ClickHouse read must reflect: the request's snapshot when ctx
// carries one (WithReadSnapshot on the request context, or the middleware's ReadSnapshotGinKey on
// a *gin.Context), else time.Now(). Background work (the dashboard warmer, the usage checker, the
// journeys producer) carries no snapshot and keeps the per-call time.Now() it always had.
func ReadSnapshotAt(ctx context.Context) time.Time {
	if ctx != nil {
		if t, ok := analytics.ReadSnapshotFrom(ctx); ok {
			return t
		}
		if t, ok := ctx.Value(ReadSnapshotGinKey).(time.Time); ok && !t.IsZero() {
			return t
		}
	}
	return time.Now()
}
