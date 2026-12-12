package main

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/aggregator"
)

// fakeRecomputer counts the calls rather than checking their result.
//
// That is the whole point: the defect -force fixes was never a wrong NUMBER, it
// was a call that never happened. A test that asserted on output would have passed
// against the broken build, because the broken build printed a perfectly sensible
// "nothing to do" and returned 0.
type fakeRecomputer struct {
	diffs     []aggregator.DayDiff // what the first PreviewRange reports
	postDiffs []aggregator.DayDiff // what the post-recompute PreviewRange reports

	previews    int
	recomputes  int
	recomputeTo time.Time

	rollupRanges     int                             // how many times WriteRollupRangeForKind was called (PULSE-182 -rollups)
	rollupKindsSeen  []aggregator.RollupKind         // every kind WriteRollupRangeForKind was called with, in call order
	rollupRangeErr   map[aggregator.RollupKind]error // if set, WriteRollupRangeForKind returns this for that kind
	rollupRangeWrote int                             // written count WriteRollupRangeForKind returns per call (default 1 if unset via rollupRangeWriteFn)

	markDirtyCalls int       // how many times MarkRollupsDirtyForRange was called (A4, w3)
	markDirtyFrom  time.Time // the `from` it was last called with
	markDirtyTo    time.Time // the `to` it was last called with
	markDirtyErr   error     // returned by the next call, then reset to nil

	onPreview func(ctx context.Context) // if set, called with each PreviewRange's context
}

func (f *fakeRecomputer) PreviewRange(ctx context.Context, _ string, _, _ time.Time) ([]aggregator.DayDiff, error) {
	f.previews++
	if f.onPreview != nil {
		f.onPreview(ctx)
	}
	if f.previews == 1 {
		return f.diffs, nil
	}
	return f.postDiffs, nil
}

func (f *fakeRecomputer) RecomputeRange(_ context.Context, _ string, _, to time.Time) (int, error) {
	f.recomputes++
	f.recomputeTo = to
	return 1, nil
}

func (f *fakeRecomputer) WriteRollupRangeForKind(_ context.Context, _ string, _, _ time.Time, kind aggregator.RollupKind) (int, error) {
	f.rollupRanges++
	f.rollupKindsSeen = append(f.rollupKindsSeen, kind)
	wrote := 1
	if f.rollupRangeWrote != 0 {
		wrote = f.rollupRangeWrote
	}
	if f.rollupRangeErr != nil {
		if err, ok := f.rollupRangeErr[kind]; ok {
			return wrote, err
		}
	}
	return wrote, nil
}

func (f *fakeRecomputer) MarkRollupsDirtyForRange(_ context.Context, _ string, from, to time.Time) error {
	f.markDirtyCalls++
	f.markDirtyFrom, f.markDirtyTo = from, to
	err := f.markDirtyErr
	f.markDirtyErr = nil
	return err
}

// The command's change-detector (PreviewRange) compares PAGEVIEWS ONLY, but the row
// it rewrites also carries bounce_rate, avg_duration, avg_scroll_depth,
// avg_visible_duration and visits. A change to how any of those is DEFINED — the
// 26-08-2026 visits split, for instance — leaves pageviews byte-identical, so the
// detector reports "no difference" and, before -force, the command returned without
// calling RecomputeRange even under -apply. Measured on production that day: -apply
// over 2026-03-12..2026-08-26 printed "nothing to do" and wrote nothing.
//
// 🔴 THE ZERO-DIFF ROWS BELOW ARE THE ENTIRE TEST. A case list that only covered
// the has-diffs paths passes identically against the broken build and proves
// nothing — which is exactly how this shipped.
//
// MUTATION CHECK, all four must go red:
//   - `!(opts.apply && opts.force)` -> `!opts.apply`  : "-apply alone" recomputes.
//   - `!(opts.apply && opts.force)` -> `!opts.force`  : "-force without -apply" recomputes.
//   - `!(opts.apply && opts.force)` -> `false`        : the read-only case recomputes.
//   - delete the whole `if len(diffs) == 0` block      : the read-only case recomputes.
func TestForceRecomputesWhenThePageviewComparisonFindsNothing(t *testing.T) {
	day := time.Date(2026, 8, 26, 0, 0, 0, 0, time.UTC)
	oneDiff := []aggregator.DayDiff{{SiteID: "site-a", Date: "2026-08-26", Stored: 4, Live: 7}}

	for _, tc := range []struct {
		name           string
		diffs          []aggregator.DayDiff
		apply, force   bool
		wantRecomputes int
		wantCode       int
		wantOutput     string
	}{
		// ── The blind spot. No pageview difference exists, yet the row may still be
		// ── wrong-by-definition. Only -apply -force may write.
		{
			name: "zero diffs, read-only: nothing is written and the blind spot is named",
			// The message matters as much as the behaviour. An operator who reads
			// "nothing to do" and stops has been told something false by omission.
			wantCode: 0, wantOutput: "-apply -force",
		},
		{
			name:  "zero diffs with -apply alone: still nothing, because -apply means 'rewrite what disagrees'",
			apply: true, wantRecomputes: 0, wantCode: 0,
		},
		{
			name:  "zero diffs with -apply -force: THE FIX — rewrites anyway",
			apply: true, force: true, wantRecomputes: 1, wantCode: 0,
		},
		{
			name:  "zero diffs with -force but no -apply: read-only wins, nothing is written",
			force: true, wantRecomputes: 0, wantCode: 0,
		},

		// ── The pre-existing paths, unchanged. Here to prove -force is additive:
		// ── a regression in any of these is a regression in the drift CronJob,
		// ── which reads this command's exit code as its entire contract.
		{
			name:  "diffs, read-only: reports and exits 2",
			diffs: oneDiff, wantRecomputes: 0, wantCode: 2, wantOutput: "1 site-days disagree",
		},
		{
			name:  "diffs with -apply: rewrites, as it always has",
			diffs: oneDiff, apply: true, wantRecomputes: 1, wantCode: 0,
		},
		{
			name:  "diffs with -apply -force: rewrites once, not twice",
			diffs: oneDiff, apply: true, force: true, wantRecomputes: 1, wantCode: 0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeRecomputer{diffs: tc.diffs}
			var out, errOut bytes.Buffer

			code := run(context.Background(), f, &out, &errOut, options{
				from:  day,
				to:    day,
				apply: tc.apply,
				force: tc.force,
			})

			if f.recomputes != tc.wantRecomputes {
				t.Errorf("RecomputeRange called %d times, want %d\nstdout:\n%s", f.recomputes, tc.wantRecomputes, out.String())
			}
			// A4 (PULSE-182 fix-round w3): every actual RecomputeRange call in the plain -apply
			// path must be followed by exactly one MarkRollupsDirtyForRange call for the SAME
			// window — never more (no double-marking), never fewer (a repaired window must not
			// silently leave stale rollups behind).
			if f.markDirtyCalls != tc.wantRecomputes {
				t.Errorf("MarkRollupsDirtyForRange called %d times, want %d (one per RecomputeRange call)\nstdout:\n%s", f.markDirtyCalls, tc.wantRecomputes, out.String())
			}
			if code != tc.wantCode {
				t.Errorf("exit code %d, want %d\nstdout:\n%s\nstderr:\n%s", code, tc.wantCode, out.String(), errOut.String())
			}
			if tc.wantOutput != "" && !strings.Contains(out.String(), tc.wantOutput) {
				t.Errorf("stdout does not mention %q:\n%s", tc.wantOutput, out.String())
			}
		})
	}
}

// -force must not narrow what gets rewritten. RecomputeRange takes the range the
// operator asked for, never the set of days the (pageviews-only) comparison
// happened to flag — a definition change flags nothing at all, so a version that
// recomputed "the disagreeing days" would repair zero of them.
func TestForceRecomputesTheWholeRequestedRange(t *testing.T) {
	from := time.Date(2026, 3, 12, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 8, 26, 0, 0, 0, 0, time.UTC)

	f := &fakeRecomputer{}
	var out, errOut bytes.Buffer

	if code := run(context.Background(), f, &out, &errOut, options{from: from, to: to, apply: true, force: true}); code != 0 {
		t.Fatalf("exit code %d, want 0\nstderr:\n%s", code, errOut.String())
	}
	if !f.recomputeTo.Equal(to) {
		t.Errorf("RecomputeRange got to=%s, want %s — the range must be the one asked for", f.recomputeTo.Format(dateLayout), to.Format(dateLayout))
	}
}

// TestApplyMarksRollupsDirtyForTheRecomputedRange pins A4 (PULSE-182 fix-round w3): the plain
// -apply path, after a successful RecomputeRange, marks the rollups dirty for the EXACT
// SAME window that was just repaired — never a narrower or wider one — so the RollupWriter picks
// the correction back up. Also pins that the mark is BEST-EFFORT: a failure there must not turn
// an otherwise-successful daily_stats/page_daily repair into a failing run (it already committed
// the data fix; losing the dirty mark costs staleness, not correctness).
func TestApplyMarksRollupsDirtyForTheRecomputedRange(t *testing.T) {
	from := time.Date(2026, 3, 12, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 8, 26, 0, 0, 0, 0, time.UTC)
	oneDiff := []aggregator.DayDiff{{SiteID: "site-a", Date: "2026-08-26", Stored: 4, Live: 7}}

	f := &fakeRecomputer{diffs: oneDiff}
	var out, errOut bytes.Buffer
	if code := run(context.Background(), f, &out, &errOut, options{from: from, to: to, apply: true}); code != 0 {
		t.Fatalf("exit code %d, want 0\nstdout:\n%s\nstderr:\n%s", code, out.String(), errOut.String())
	}
	if f.markDirtyCalls != 1 {
		t.Fatalf("MarkRollupsDirtyForRange called %d times, want 1", f.markDirtyCalls)
	}
	if !f.markDirtyFrom.Equal(from) || !f.markDirtyTo.Equal(to) {
		t.Errorf("MarkRollupsDirtyForRange got from=%s to=%s, want from=%s to=%s — the recomputed window and the dirty-marked window must be identical",
			f.markDirtyFrom.Format(dateLayout), f.markDirtyTo.Format(dateLayout), from.Format(dateLayout), to.Format(dateLayout))
	}

	// Best-effort: a dirty-marking failure must not fail the command.
	f2 := &fakeRecomputer{diffs: oneDiff, markDirtyErr: fmt.Errorf("db unavailable")}
	var out2, errOut2 bytes.Buffer
	code := run(context.Background(), f2, &out2, &errOut2, options{from: from, to: to, apply: true})
	if code != 0 {
		t.Errorf("exit code %d, want 0 even though MarkRollupsDirtyForRange failed — it is best-effort, not a gate on the command's success\nstdout:\n%s\nstderr:\n%s", code, out2.String(), errOut2.String())
	}
	if !strings.Contains(errOut2.String(), "db unavailable") {
		t.Errorf("stderr does not surface the MarkRollupsDirtyForRange failure (it must be reported, not swallowed silently):\n%s", errOut2.String())
	}
}

// recomputeTestKind is a second registered kind for this package's tests only (the production
// registry holds one, 'funnels', since the dashboard kind was retired with dashboard_daily, PUL-17
// Phase 2): with a single kind, "every registered kind" and "the one kind, hardcoded" cannot be told
// apart. No test here runs a real writer — fakeRecomputer stands in for the aggregator.
const recomputeTestKind aggregator.RollupKind = "recompute-test-kind"

func init() {
	aggregator.RegisterRollupKind(recomputeTestKind, func(context.Context, *sql.Tx, string, time.Time, time.Time) error { return nil })
}

// TestRollupsBackfillsAllRegisteredKindsByDefault pins the PULSE-182 lane contract's integration
// requirement: "cmd/recompute-daily-stats -rollups must backfill ALL registered kinds". Without
// opts.kinds, the -rollups path must call WriteRollupRangeForKind once for EVERY kind
// aggregator.RegisteredRollupKinds() returns, and the count must track the registry (not a
// hardcoded count), so a kind registered after this test is written is still covered without
// editing it.
//
// MUTATION CHECK: the -rollups branch calling WriteRollupRangeForKind(..., "funnels") once,
// unconditionally, makes this red — len(f.rollupKindsSeen) drops to 1 and recomputeTestKind is
// absent from it.
func TestRollupsBackfillsAllRegisteredKindsByDefault(t *testing.T) {
	registered := aggregator.RegisteredRollupKinds()
	if len(registered) < 2 {
		t.Fatalf("expected the funnels kind and this package's test kind to be registered, got %v — an init() did not run", registered)
	}

	from := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)

	f := &fakeRecomputer{}
	var out, errOut bytes.Buffer
	code := run(context.Background(), f, &out, &errOut, options{from: from, to: to, apply: true, rollups: true})
	if code != 0 {
		t.Fatalf("exit code %d, want 0\nstdout:\n%s\nstderr:\n%s", code, out.String(), errOut.String())
	}
	if f.rollupRanges != len(registered) {
		t.Errorf("WriteRollupRangeForKind called %d times, want %d (one per registered kind: %v)", f.rollupRanges, len(registered), registered)
	}
	seen := map[aggregator.RollupKind]bool{}
	for _, k := range f.rollupKindsSeen {
		seen[k] = true
	}
	for _, want := range registered {
		if !seen[want] {
			t.Errorf("kind %q was never backfilled; kinds seen: %v", want, f.rollupKindsSeen)
		}
	}
	for _, want := range []aggregator.RollupKind{aggregator.RollupKindFunnels, recomputeTestKind} {
		if !seen[want] {
			t.Errorf("expected lane kind %q among the registered kinds backfilled, got %v", want, f.rollupKindsSeen)
		}
	}
}

// TestRollupsKindsFlagRestrictsTheBackfillToNamedKinds pins -kinds as a real filter, not merely
// accepted and ignored: with opts.kinds set, run() must call WriteRollupRangeForKind ONLY for the
// named kinds, in the order given, and never for a registered kind left off the list.
func TestRollupsKindsFlagRestrictsTheBackfillToNamedKinds(t *testing.T) {
	from := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)

	for _, tc := range []struct {
		name  string
		kinds []aggregator.RollupKind
	}{
		// Registration order is funnels, then this package's test kind: the reverse proves -kinds'
		// own order is kept.
		{"order", []aggregator.RollupKind{recomputeTestKind, aggregator.RollupKindFunnels}},
		{"subset", []aggregator.RollupKind{aggregator.RollupKindFunnels}},
	} {
		f := &fakeRecomputer{}
		var out, errOut bytes.Buffer
		code := run(context.Background(), f, &out, &errOut, options{
			from: from, to: to, apply: true, rollups: true, kinds: tc.kinds,
		})
		if code != 0 {
			t.Fatalf("%s: exit code %d, want 0\nstdout:\n%s\nstderr:\n%s", tc.name, code, out.String(), errOut.String())
		}
		if len(f.rollupKindsSeen) != len(tc.kinds) {
			t.Fatalf("%s: WriteRollupRangeForKind called for kinds %v, want exactly %v", tc.name, f.rollupKindsSeen, tc.kinds)
		}
		for i, k := range tc.kinds {
			if f.rollupKindsSeen[i] != k {
				t.Errorf("%s: kind at position %d = %q, want %q (order must match -kinds, not registration order): got %v", tc.name, i, f.rollupKindsSeen[i], k, f.rollupKindsSeen)
			}
		}
	}
}

// TestRollupsStopsOnTheFirstKindsFailure pins that a failure backfilling one kind reports which
// kind failed and does not silently swallow it as success — the same "no silent failures" contract
// every other write path in this command already keeps.
func TestRollupsStopsOnTheFirstKindsFailure(t *testing.T) {
	from := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)

	f := &fakeRecomputer{
		rollupRangeErr: map[aggregator.RollupKind]error{
			aggregator.RollupKindFunnels: fmt.Errorf("lock contention"),
		},
	}
	var out, errOut bytes.Buffer
	code := run(context.Background(), f, &out, &errOut, options{
		from: from, to: to, apply: true, rollups: true,
		kinds: []aggregator.RollupKind{aggregator.RollupKindFunnels, recomputeTestKind},
	})
	if code != 1 {
		t.Fatalf("exit code %d, want 1\nstdout:\n%s\nstderr:\n%s", code, out.String(), errOut.String())
	}
	if !strings.Contains(errOut.String(), "funnels") || !strings.Contains(errOut.String(), "lock contention") {
		t.Errorf("stderr does not name the failing kind and its error: %s", errOut.String())
	}
	if len(f.rollupKindsSeen) != 1 {
		t.Errorf("kinds seen %v, want exactly [funnels] — the next kind must not run after funnels failed", f.rollupKindsSeen)
	}
}
