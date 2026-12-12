package api

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// ══════════════════════════════════════════════════════════════════════════
// PULSE-236 gate fixer, step 3 — shadowDiffExplainedByLateRows / classifyShadowSkew.
// ══════════════════════════════════════════════════════════════════════════

// ─── shadowDiffExplainedByLateRows ──────────────────────────────────────────────────────────

func TestShadowDiffExplainedByLateRowsNeverExplainsAQuietSiteMismatch(t *testing.T) {
	got := &DashboardResponse{Stats: &database.Stats{Pageviews: 100, Visitors: 50, Visits: 60}}
	want := &DashboardResponse{Stats: &database.Stats{Pageviews: 95, Visitors: 50, Visits: 60}}
	diffs := []string{"headline.pageviews"}

	// late == 0: a quiet site, nothing arrived between the two builds — this MUST stay a real
	// mismatch, never skew, no matter how small the numeric diff is.
	if shadowDiffExplainedByLateRows(got, want, diffs, 0) {
		t.Error("lateRows=0 must never explain any diff — this is the real-divergence case the classifier exists to catch")
	}
	if shadowDiffExplainedByLateRows(got, want, diffs, -3) {
		t.Error("a negative lateRows must never explain a diff")
	}
}

func TestShadowDiffExplainedByLateRowsHeadlineWithinBound(t *testing.T) {
	got := &DashboardResponse{Stats: &database.Stats{Pageviews: 103, Visitors: 52, Visits: 61}}
	want := &DashboardResponse{Stats: &database.Stats{Pageviews: 100, Visitors: 50, Visits: 60}}
	diffs := []string{"headline.pageviews", "headline.visitors", "headline.visits"}

	if !shadowDiffExplainedByLateRows(got, want, diffs, 3) {
		t.Error("every diff (<=3) with lateRows=3: want explained")
	}
	if shadowDiffExplainedByLateRows(got, want, diffs, 2) {
		t.Error("pageviews diff is 3, lateRows=2: want NOT explained")
	}
}

func TestShadowDiffExplainedByLateRowsDirectionAgnostic(t *testing.T) {
	// got can be EITHER side of want — a late row seen by ClickHouse but not yet by the
	// (earlier) Postgres build makes got > want, but the magnitude bound must not assume a sign.
	got := &DashboardResponse{Stats: &database.Stats{Pageviews: 97, Visitors: 50, Visits: 60}}
	want := &DashboardResponse{Stats: &database.Stats{Pageviews: 100, Visitors: 50, Visits: 60}}
	diffs := []string{"headline.pageviews"}

	if !shadowDiffExplainedByLateRows(got, want, diffs, 3) {
		t.Error("got < want by 3, lateRows=3: want explained regardless of direction")
	}
}

func TestShadowDiffExplainedByLateRowsCardCounts(t *testing.T) {
	mk := func(n int) []*database.TopPage {
		pages := make([]*database.TopPage, n)
		for i := range pages {
			pages[i] = &database.TopPage{}
		}
		return pages
	}
	got := &DashboardResponse{TopPages: mk(6)}
	want := &DashboardResponse{TopPages: mk(5)}
	diffs := []string{"page.count"}

	if !shadowDiffExplainedByLateRows(got, want, diffs, 1) {
		t.Error("one extra distinct page, lateRows=1: want explained")
	}
	if shadowDiffExplainedByLateRows(got, want, diffs, 0) {
		t.Error("lateRows=0: want NOT explained")
	}
}

func TestShadowDiffExplainedByLateRowsPresenceAndScrollAreNeverExplained(t *testing.T) {
	statsA := &database.Stats{Pageviews: 10, Visitors: 5, Visits: 6}
	cases := []struct {
		name string
		got  *DashboardResponse
		want *DashboardResponse
	}{
		{"headline.presence", &DashboardResponse{Stats: statsA}, &DashboardResponse{Stats: nil}},
		{"scroll.presence", &DashboardResponse{ScrollDepth: &database.ScrollDepthDistribution{}}, &DashboardResponse{ScrollDepth: nil}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			diffs := tspShadowDiffs(tc.got, tc.want)
			if len(diffs) == 0 {
				t.Fatalf("setup produced no diff for %s", tc.name)
			}
			// However large a lateRows value, a presence/shape mismatch is never explained.
			if shadowDiffExplainedByLateRows(tc.got, tc.want, diffs, 1000) {
				t.Errorf("%s must never be explained by late rows, at any magnitude", tc.name)
			}
		})
	}
}

func TestShadowDiffExplainedByLateRowsEveryDiffMustBeExplained(t *testing.T) {
	// Pageviews diff fits lateRows, but visitors diff does not — the WHOLE diff set must be
	// explained, not merely the first entry.
	got := &DashboardResponse{Stats: &database.Stats{Pageviews: 101, Visitors: 60, Visits: 60}}
	want := &DashboardResponse{Stats: &database.Stats{Pageviews: 100, Visitors: 50, Visits: 60}}
	diffs := []string{"headline.pageviews", "headline.visitors"}

	if shadowDiffExplainedByLateRows(got, want, diffs, 1) {
		t.Error("visitors diff is 10 > lateRows=1: the whole diff set must be NOT explained")
	}
}

// ─── classifyShadowSkew ─────────────────────────────────────────────────────────────────────

// fakeLateRowCounter is a test double for lateRowCounter — no real ClickHouse connection
// needed to exercise classifyShadowSkew's "measured" branch.
type fakeLateRowCounter struct {
	n   int
	err error
}

func (f fakeLateRowCounter) LateRowCount(ctx context.Context, siteID string, start, end, since time.Time) (int, error) {
	return f.n, f.err
}

func TestClassifyShadowSkewRangeEndedBeforeSnapshotStaysStrict(t *testing.T) {
	snapshotAt := time.Now()
	in := database.TodaySinglePassInput{StartDate: snapshotAt.Add(-48 * time.Hour), EndDate: snapshotAt.Add(-24 * time.Hour)}
	got := &DashboardResponse{Stats: &database.Stats{Pageviews: 10}}
	want := &DashboardResponse{Stats: &database.Stats{Pageviews: 9}}
	diffs := []string{"headline.pageviews"}

	// A counter that would (wrongly) say "plenty of late rows" — proving the strict branch
	// never even asks it, because a closed range has no "still arriving" window.
	cc := fakeLateRowCounter{n: 1000}
	result, lateRows := classifyShadowSkew(context.Background(), cc, "site-1", in, snapshotAt, diffs, got, want)
	if result != "mismatch" || lateRows != 0 {
		t.Errorf("closed range: got (%q, %d), want (\"mismatch\", 0)", result, lateRows)
	}
}

func TestClassifyShadowSkewMeasuredExplainedIsIngestSkew(t *testing.T) {
	snapshotAt := time.Now()
	in := database.TodaySinglePassInput{StartDate: snapshotAt.Add(-time.Hour), EndDate: snapshotAt.Add(time.Minute)}
	got := &DashboardResponse{Stats: &database.Stats{Pageviews: 103, Visitors: 50, Visits: 60}}
	want := &DashboardResponse{Stats: &database.Stats{Pageviews: 100, Visitors: 50, Visits: 60}}
	diffs := []string{"headline.pageviews"}

	cc := fakeLateRowCounter{n: 5}
	result, lateRows := classifyShadowSkew(context.Background(), cc, "site-1", in, snapshotAt, diffs, got, want)
	if result != "ingest_skew" || lateRows != 5 {
		t.Errorf("explained diff with 5 late rows: got (%q, %d), want (\"ingest_skew\", 5)", result, lateRows)
	}
}

func TestClassifyShadowSkewMeasuredUnexplainedStaysMismatch(t *testing.T) {
	snapshotAt := time.Now()
	in := database.TodaySinglePassInput{StartDate: snapshotAt.Add(-time.Hour), EndDate: snapshotAt.Add(time.Minute)}
	got := &DashboardResponse{Stats: &database.Stats{Pageviews: 200, Visitors: 50, Visits: 60}}
	want := &DashboardResponse{Stats: &database.Stats{Pageviews: 100, Visitors: 50, Visits: 60}}
	diffs := []string{"headline.pageviews"}

	cc := fakeLateRowCounter{n: 5}
	result, lateRows := classifyShadowSkew(context.Background(), cc, "site-1", in, snapshotAt, diffs, got, want)
	if result != "mismatch" || lateRows != 5 {
		t.Errorf("a 100-pageview diff with only 5 late rows: got (%q, %d), want (\"mismatch\", 5)", result, lateRows)
	}
}

func TestClassifyShadowSkewZeroLateRowsNeverSkewsAQuietSite(t *testing.T) {
	snapshotAt := time.Now()
	in := database.TodaySinglePassInput{StartDate: snapshotAt.Add(-time.Hour), EndDate: snapshotAt.Add(time.Minute)}
	got := &DashboardResponse{Stats: &database.Stats{Pageviews: 101, Visitors: 50, Visits: 60}}
	want := &DashboardResponse{Stats: &database.Stats{Pageviews: 100, Visitors: 50, Visits: 60}}
	diffs := []string{"headline.pageviews"}

	cc := fakeLateRowCounter{n: 0}
	result, lateRows := classifyShadowSkew(context.Background(), cc, "site-1", in, snapshotAt, diffs, got, want)
	if result != "mismatch" || lateRows != 0 {
		t.Errorf("late=0 on a range reaching snapshotAt: got (%q, %d), want (\"mismatch\", 0) — a real diff on a quiet site must never read as skew", result, lateRows)
	}
}

func TestClassifyShadowSkewCountQueryFailureStaysStrict(t *testing.T) {
	snapshotAt := time.Now()
	in := database.TodaySinglePassInput{StartDate: snapshotAt.Add(-time.Hour), EndDate: snapshotAt.Add(time.Minute)}
	got := &DashboardResponse{Stats: &database.Stats{Pageviews: 101, Visitors: 50, Visits: 60}}
	want := &DashboardResponse{Stats: &database.Stats{Pageviews: 100, Visitors: 50, Visits: 60}}
	diffs := []string{"headline.pageviews"}

	cc := fakeLateRowCounter{err: errors.New("boom")}
	result, lateRows := classifyShadowSkew(context.Background(), cc, "site-1", in, snapshotAt, diffs, got, want)
	if result != "mismatch" || lateRows != 0 {
		t.Errorf("LateRowCount error: got (%q, %d), want (\"mismatch\", 0) — a measurement failure is never assumed in skew's favour", result, lateRows)
	}
}
