package daystatebuilder

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/edition"
)

// TestBuilderRebuildsADayBuiltInTheOtherLsnDomain (Phase 4 step 7): before the cut (or after its
// rollback) the builder must rebuild a day built at a nanosecond ingest watermark, or it would never be
// rebuilt while CDC lands rows on it; after the cut a day built at a WAL LSN is left to its markers.
func TestBuilderRebuildsADayBuiltInTheOtherLsnDomain(t *testing.T) {
	const lsn, ns = uint64(1_492_900_000_000), uint64(1_760_000_000_000_000_000)
	now := time.Date(2026, 10, 11, 12, 0, 0, 0, time.UTC)
	st := func(built, marker uint64) []DayStatus {
		return []DayStatus{{Day: now.Add(-48 * time.Hour), MarkerLSN: marker,
			Meta: MetaSnapshot{Exists: true, BuiltLSN: built, TZ: "UTC", DefHash: "h", BuiltAt: now.Add(-time.Hour)}}}
	}
	stale := func(l *Loop, s []DayStatus) bool {
		got, _ := IsStale(l.judgeDomains(s)[0].Meta, l.judgeDomains(s)[0].MarkerLSN, "UTC", "h", false, false, false, now)
		return got
	}
	before := &Loop{Cfg: &Config{}}
	after := &Loop{Cfg: &Config{IngestCut: true}}
	if !stale(before, st(ns, lsn)) {
		t.Error("before the cut, a day built at an ingest watermark is not rebuilt")
	}
	if stale(before, st(lsn, lsn-1)) {
		t.Error("before the cut, a clean LSN-built day is rebuilt")
	}
	if stale(after, st(lsn, lsn-1)) {
		t.Error("after the cut, an LSN-built day with no marker since is rebuilt")
	}
	if !stale(after, st(lsn, ns)) {
		t.Error("after the cut, an LSN-built day with a nanosecond marker is not rebuilt")
	}
	if got := before.judgeDomains(st(ns, 5))[0].MarkerLSN; got != math.MaxUint64 {
		t.Errorf("marker raised to %d; want the top", got)
	}
}

// TestCommunityBuilderTakesTheCutWhenUnset checks each edition's own answer: the Community Edition's builder
// reads an unset INGEST_TARGET as the cut, as its server does (config.ParseIngestTarget), and Cloud's as before it.
func TestCommunityBuilderTakesTheCutWhenUnset(t *testing.T) {
	if got, err := parseIngestTarget(""); err != nil || got != edition.IsCommunity() {
		t.Errorf("parseIngestTarget(\"\") = %v, %v; want %v", got, err, edition.IsCommunity())
	}
}

// TestIngestTargetIsStrictForTheBuilder: the builder reads INGEST_TARGET exactly as pulse-backend
// does, unset included: before the cut in Cloud, after it in the Community Edition.
func TestIngestTargetIsStrictForTheBuilder(t *testing.T) {
	for raw, want := range map[string]bool{"": edition.IsCommunity(), "postgres": false, "clickhouse": true} {
		got, err := parseIngestTarget(raw)
		if err != nil || got != want {
			t.Errorf("parseIngestTarget(%q) = %v, %v; want %v", raw, got, err, want)
		}
	}
	for _, raw := range []string{"ClickHouse", "ch", "true", "on"} {
		if _, err := parseIngestTarget(raw); err == nil {
			t.Errorf("parseIngestTarget(%q) accepted", raw)
		}
	}
}

// TestBuilderHasNoWatermarkWithoutTheCut (Phase 4 step 8): pulse-cdc is retired, so without the cut there
// is no production watermark to build at: the builder refuses rather than read one that never moves.
// Only a test fixture loaded the pre-cut way supplies its own (PreCutWatermark), and that one is used.
func TestBuilderHasNoWatermarkWithoutTheCut(t *testing.T) {
	if _, _, err := (&Loop{Cfg: &Config{}}).watermark(context.Background()); !errors.Is(err, errNoWatermarkBeforeTheCut) {
		t.Fatalf("watermark without the cut and without a fixture reader: %v; want errNoWatermarkBeforeTheCut", err)
	}
	at := time.Date(2026, 10, 12, 0, 0, 0, 0, time.UTC)
	l := &Loop{Cfg: &Config{}, PreCutWatermark: func(context.Context, *sql.DB) (uint64, time.Time, error) { return 42, at, nil }}
	if lsn, commit, err := l.watermark(context.Background()); err != nil || lsn != 42 || !commit.Equal(at) {
		t.Fatalf("watermark with a fixture reader = (%d, %s, %v); want (42, %s, nil)", lsn, commit, err, at)
	}
}
