package database

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"time"
)

// SessionSpan is a session's rows in ClickHouse: the first and last timestamp, and how many.
type SessionSpan struct {
	First, Last time.Time
	Rows        int64
}

// ConvictionSpans reads sessions' spans from ClickHouse (chdash.Client.SessionSpans), and which holds
// the bot filter changed (chdash.Client.HoldChangesSince). The aggregator's self-heal is its one reader
// (selfheal_spans.go).
type ConvictionSpans interface {
	SessionSpans(ctx context.Context, siteID string, sessionIDs []string) (map[string]SessionSpan, error)
	HoldChangesSince(ctx context.Context, since time.Time) ([]HoldChange, error)
}

// HoldChange is one (site, session) whose row in pulse.conviction_holds the bot filter wrote (a hold, a
// release, a manual hold) at or after a given instant, and the time of its newest such write.
type HoldChange struct {
	SiteID, SessionID string
	ChangedAt         time.Time
}

type convictionSpansBox struct{ s ConvictionSpans }

// convictionSpans is per process, like eventstore.Current: the system of record is a property of
// the deployment, and every Client of one process sees the same.
var convictionSpans atomic.Pointer[convictionSpansBox]

// SetConvictionSpans installs the ClickHouse source (INGEST_TARGET=clickhouse). nil removes it.
// cmd/server calls it once at boot; tests set and reset it.
func SetConvictionSpans(s ConvictionSpans) {
	if s == nil {
		convictionSpans.Store(nil)
		return
	}
	convictionSpans.Store(&convictionSpansBox{s: s})
}

func currentConvictionSpans() ConvictionSpans {
	if b := convictionSpans.Load(); b != nil {
		return b.s
	}
	return nil
}

// ErrIngestCutNotWired is a read refused because the ingest cut is declared (SetPostgresEventsRetired,
// INGEST_TARGET=clickhouse) and the ClickHouse source it needs (SetConvictionSpans) is not installed: a
// boot-order fault, or a test that declared the cut without one. Reading Postgres `events` instead
// would read a table frozen at the cut.
var ErrIngestCutNotWired = errors.New("ingest cut is declared (INGEST_TARGET=clickhouse) but its ClickHouse source for this read is not installed yet: refused rather than reading Postgres")

// readSessionSpans reads the spans of sessionIDs on siteID. With the cut declared and no spans source
// installed it is ErrIngestCutNotWired, never an empty answer.
func readSessionSpans(ctx context.Context, siteID string, sessionIDs []string) (map[string]SessionSpan, error) {
	src := currentConvictionSpans()
	if src == nil {
		if PostgresEventsRetired() {
			return nil, fmt.Errorf("session spans: no ClickHouse source installed: %w", ErrIngestCutNotWired)
		}
		return map[string]SessionSpan{}, nil
	}
	if len(sessionIDs) == 0 {
		return map[string]SessionSpan{}, nil
	}
	spans, err := src.SessionSpans(ctx, siteID, sessionIDs)
	if err != nil {
		return nil, fmt.Errorf("session spans: read from ClickHouse: %w", err)
	}
	return spans, nil
}
