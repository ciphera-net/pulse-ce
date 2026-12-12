package database

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestSpansRefuseWhenTheCutIsDeclaredWithoutTheirSource: with the ingest cut declared
// (INGEST_TARGET=clickhouse) and no ClickHouse spans source installed, the self-heal's reads refuse
// instead of answering from the frozen Postgres `events` or answering empty: an empty answer would
// leave every changed day unrepaired. No database is touched: the refusal comes first (a zero Client
// would panic on any Postgres statement).
func TestSpansRefuseWhenTheCutIsDeclaredWithoutTheirSource(t *testing.T) {
	SetPostgresEventsRetired(true)
	SetConvictionSpans(nil)
	t.Cleanup(func() { SetPostgresEventsRetired(false) })
	if _, err := readSessionSpans(context.Background(), "site", []string{"s1"}); !errors.Is(err, ErrIngestCutNotWired) {
		t.Fatalf("readSessionSpans = %v; want ErrIngestCutNotWired", err)
	}
	if _, err := (&Client{}).ConvictionChangedSpans(context.Background(), time.Now().Add(-time.Hour)); !errors.Is(err, ErrPostgresEventsRetired) {
		t.Fatalf("ConvictionChangedSpans = %v; want ErrPostgresEventsRetired", err)
	}
}

// TestNoCutReadsNoSpans: without the cut and with no source, readSessionSpans answers empty (the
// Postgres self-heal joins its decisions to `events` instead).
func TestNoCutReadsNoSpans(t *testing.T) {
	SetPostgresEventsRetired(false)
	SetConvictionSpans(nil)
	spans, err := readSessionSpans(context.Background(), "site", []string{"s1"})
	if err != nil || len(spans) != 0 {
		t.Fatalf("readSessionSpans without the cut = %v, %v; want empty, nil", spans, err)
	}
}
