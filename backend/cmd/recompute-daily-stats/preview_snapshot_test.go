package main

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/aggregator"
	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/database"
)

// Every comparison pass reads at ONE snapshot (previewSnapshot). Without it each site-day's
// ClickHouse count took its own time.Now() and waited for the ingest watermark to pass it: the
// nightly 90-day check spent ~1 s polling per site-day and outran its CronJob deadline
// (12-10-2026). The pass's reads must all see the same instant, taken when the pass starts, and
// the post-recompute pass must take a later one (it has to read after the rewrite).
func TestEveryPreviewPassReadsAtOneSnapshot(t *testing.T) {
	day := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	var passes []time.Time
	f := &fakeRecomputer{
		diffs: []aggregator.DayDiff{{SiteID: "site-a", Date: "2026-10-01", Stored: 4, Live: 7}},
	}
	f.onPreview = func(ctx context.Context) {
		snap, ok := analytics.ReadSnapshotFrom(ctx)
		if !ok {
			t.Fatalf("PreviewRange ran without a read snapshot: every site-day read would wait for the watermark to pass its own time.Now()")
		}
		// Two reads of the same pass, apart in time, must see the same instant.
		first := database.ReadSnapshotAt(ctx)
		time.Sleep(3 * time.Millisecond)
		if second := database.ReadSnapshotAt(ctx); !second.Equal(first) || !first.Equal(snap) {
			t.Fatalf("one pass read at %v, then %v (snapshot %v): want one instant for the whole pass", first, second, snap)
		}
		passes = append(passes, snap)
		time.Sleep(3 * time.Millisecond)
	}

	before := time.Now()
	var out, errOut bytes.Buffer
	if code := run(context.Background(), f, &out, &errOut, options{from: day, to: day, apply: true}); code != 0 {
		t.Fatalf("exit %d\nstdout:\n%s\nstderr:\n%s", code, out.String(), errOut.String())
	}
	if len(passes) != 2 {
		t.Fatalf("%d preview passes, want 2 (the comparison and the post-recompute check)", len(passes))
	}
	if passes[0].Before(before) {
		t.Errorf("the first pass reads at %v, before the run started (%v): a snapshot from the past makes every watermark wait succeed at once", passes[0], before)
	}
	if !passes[1].After(passes[0]) {
		t.Errorf("the post-recompute pass reads at %v, not after the first pass's %v: it must read after the rewrite", passes[1], passes[0])
	}
}
