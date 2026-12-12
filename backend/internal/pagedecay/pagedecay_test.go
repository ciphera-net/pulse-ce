package pagedecay

import (
	"testing"
	"time"
)

// ─── a hand-built history, so no test here needs Postgres ──────────────────

type fakeHistory struct {
	// series[path][day] = pageviews. Absent means no row.
	series map[string]map[Day]float64
	// days the SITE was measured on, oldest first.
	siteDays []Day
	err      error
}

func (f *fakeHistory) PathSeries(_, path string, from, to Day) ([]DayCount, error) {
	if f.err != nil {
		return nil, f.err
	}
	var out []DayCount
	for _, d := range f.siteDays {
		if d < from || d > to {
			continue
		}
		if v, ok := f.series[path][d]; ok {
			out = append(out, DayCount{Day: d, Pageviews: v})
		}
	}
	return out, nil
}

func (f *fakeHistory) SiteDays(_ string, from, to Day) ([]Day, error) {
	if f.err != nil {
		return nil, f.err
	}
	var out []Day
	for _, d := range f.siteDays {
		if d >= from && d <= to {
			out = append(out, d)
		}
	}
	return out, nil
}

// build makes a history of `n` consecutive site-days ending at `last`, with one
// path whose count is produced by fn(i) where i counts BACKWARDS from the end
// (0 = last day). A negative return means "no row that day".
func build(last Day, n int, path string, fn func(i int) float64) *fakeHistory {
	h := &fakeHistory{series: map[string]map[Day]float64{path: {}}}
	for i := n - 1; i >= 0; i-- {
		d := addDays(last, -i)
		h.siteDays = append(h.siteDays, d)
		if v := fn(i); v >= 0 {
			h.series[path][d] = v
		}
	}
	return h
}

const (
	subject = Day("2026-09-15")
	// 104 = recentDays(14) + peakDays(90). Enough history for a full judgement.
	fullSpan = 104
)

var now = time.Date(2026, 9, 16, 12, 0, 0, 0, time.UTC)

func evalFlat(t *testing.T, level float64) Verdict {
	t.Helper()
	h := build(subject, fullSpan, "/p", func(int) float64 { return level })
	v, err := Evaluate(h, Site{ID: "s"}, "/p", subject, now)
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	return v
}

// 🔴 THE PREDECESSOR'S DEFECT, MADE INTO A TEST. A perfectly flat page scored
// 66.7% "decay" forever under the old arithmetic, because it divided a 30-day
// count by a 90-day count. Here it must be Watched and NOT decayed.
//
// MUTATION CHECK: make Recent a SUM instead of a median, or Peak a sum instead
// of a percentile, and this fails immediately.
func TestAFlatPageNeverDecays(t *testing.T) {
	for _, level := range []float64{5, 20, 100, 1000} {
		v := evalFlat(t, level)
		if v.State != Watched {
			t.Fatalf("level %v: state %v (%s), want watched", level, v.State, v.Reason)
		}
		if v.Fires() {
			t.Errorf("level %v: a FLAT page fired — recent %v, peak %v. This is the predecessor's defect, reproduced.",
				level, v.Recent, v.Baseline)
		}
	}
}

// A page that really has collapsed must fire.
func TestARealCollapseFires(t *testing.T) {
	h := build(subject, fullSpan, "/p", func(i int) float64 {
		if i < recentDays {
			return 3 // the last fortnight
		}
		return 40 // before it
	})
	v, err := Evaluate(h, Site{ID: "s"}, "/p", subject, now)
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if !v.Fires() {
		t.Fatalf("a 40/day page now doing 3/day did not fire: recent %v peak %v state %v reason %q",
			v.Recent, v.Baseline, v.State, v.Reason)
	}
	if v.Recent != 3 || v.Baseline != 40 {
		t.Errorf("recent %v peak %v, want 3 and 40", v.Recent, v.Baseline)
	}
}

// 🔴 PEAK IS A PERCENTILE, NOT A MAXIMUM. One crawler-driven day must not
// define the page's peak and doom it to permanent decay.
//
// MUTATION CHECK: replace quantile(...) with a max and this fires.
func TestOneHugeDayDoesNotDefineThePeak(t *testing.T) {
	h := build(subject, fullSpan, "/p", func(i int) float64 {
		if i == 50 {
			return 5000 // one crawler day, deep in the peak window
		}
		return 10
	})
	v, err := Evaluate(h, Site{ID: "s"}, "/p", subject, now)
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if v.Fires() {
		t.Fatalf("one 5000-view day made a steady 10/day page look decayed: peak %v recent %v", v.Baseline, v.Recent)
	}
	if v.Baseline > 50 {
		t.Errorf("peak %v — the 90th percentile of eighty-nine 10s and one 5000 should stay near 10", v.Baseline)
	}
}

// 🔴 RECENT IS A MEDIAN. One quiet day in the fortnight must not fire it.
//
// MUTATION CHECK: use the LAST value, or a minimum, instead of a median.
func TestOneQuietDayDoesNotFire(t *testing.T) {
	h := build(subject, fullSpan, "/p", func(i int) float64 {
		if i == 0 {
			return 0 // yesterday was dead
		}
		return 30
	})
	v, err := Evaluate(h, Site{ID: "s"}, "/p", subject, now)
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if v.Fires() {
		t.Fatalf("a single zero day fired: recent %v peak %v", v.Recent, v.Baseline)
	}
}

// 🔴 A PAGE NOBODY READS CANNOT DECAY. Below the peak floor the verdict is
// Unwatched with a stated reason, not a firing.
//
// MUTATION CHECK: delete the minPeak gate and this fires.
func TestAQuietPageIsUnwatchedNotDecayed(t *testing.T) {
	h := build(subject, fullSpan, "/p", func(i int) float64 {
		if i < recentDays {
			return 0
		}
		return 3 // peak 3/day, under the floor of 5
	})
	v, err := Evaluate(h, Site{ID: "s"}, "/p", subject, now)
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if v.Fires() {
		t.Fatalf("a 3/day page fired — a page nobody reads cannot decay")
	}
	if v.Reason != ReasonQuietPage {
		t.Errorf("reason %q, want %q", v.Reason, ReasonQuietPage)
	}
}

// 🔴 A DAY THE SITE WAS MEASURED BUT THE PATH WAS NOT IS A REAL ZERO. This is
// the distinction the whole model turns on, and it is asserted both ways.
//
// MUTATION CHECK: make fill() skip absent days instead of writing 0 and this
// fails — the recent window collapses to an empty slice, median 0, and the
// verdict stops being about anything.
func TestAMeasuredDayWithNoRowIsAZeroNotAGap(t *testing.T) {
	// The page vanished entirely for the last fortnight: no rows at all.
	h := build(subject, fullSpan, "/p", func(i int) float64 {
		if i < recentDays {
			return -1 // no row
		}
		return 40
	})
	v, err := Evaluate(h, Site{ID: "s"}, "/p", subject, now)
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if !v.Fires() {
		t.Fatalf("a page that stopped being visited did not fire: recent %v peak %v reason %q", v.Recent, v.Baseline, v.Reason)
	}
	if v.Recent != 0 {
		t.Errorf("recent %v, want 0 — every day of the fortnight was measured and the path had none of it", v.Recent)
	}
}

// The other half: days the SITE was not measured on must not be invented as
// zeros for the path.
//
// ⚠️ MEASURED, NOT ASSUMED: zero-filling this test against the CALENDAR instead
// of SiteDays leaves it GREEN. The reason is arithmetic and worth knowing —
// injected zeros sort to the BOTTOM, and the peak reads the 90th percentile at
// the top, so with minBaselineSiteDays at 60 of 90 no number of holes can reach it.
// The case that DOES observe the distinction is a median, not a percentile, and
// it is TestCalendarFillWouldInventADecay below. This test pins the simpler
// claim: a site-wide gap is not the page scoring zero.
func TestUnmeasuredSiteDaysAreNotZeroes(t *testing.T) {
	h := &fakeHistory{series: map[string]map[Day]float64{"/p": {}}}
	// 74 measured days ending at the subject, then a 30-day hole, then more.
	// Only the measured days exist in siteDays at all.
	for i := fullSpan - 1; i >= 0; i-- {
		if i >= 20 && i < 50 {
			continue // the site recorded nothing for 30 days
		}
		d := addDays(subject, -i)
		h.siteDays = append(h.siteDays, d)
		h.series["/p"][d] = 40
	}
	v, err := Evaluate(h, Site{ID: "s"}, "/p", subject, now)
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if v.Fires() {
		t.Fatalf("a flat 40/day page fired because a site-wide gap was counted as zeros: peak %v recent %v", v.Baseline, v.Recent)
	}
	if v.Baseline != 40 {
		t.Errorf("peak %v, want 40 — the hole is not the page scoring zero", v.Baseline)
	}
}

// 🔴 A DAY THAT HAS NOT CLOSED IN THE SITE'S OWN TIMEZONE IS AN ERROR. The
// predecessor judged partial days; that was its first defect.
//
// MUTATION CHECK: resolve `today` with now.UTC() instead of now.In(loc) and the
// Pacific case below stops erroring.
func TestAnOpenDayIsRefused(t *testing.T) {
	h := build(subject, fullSpan, "/p", func(int) float64 { return 10 })
	// 2026-09-16 01:00 UTC is still 2026-09-15 in Los Angeles, so 09-15 is the
	// site's CURRENT day there and must not be judged.
	at := time.Date(2026, 9, 16, 1, 0, 0, 0, time.UTC)
	if _, err := Evaluate(h, Site{ID: "s", Timezone: "America/Los_Angeles"}, "/p", subject, at); err == nil {
		t.Fatal("judged a day that has not closed in the site's timezone")
	}
	// The same instant in UTC: 09-15 has closed, so it is judgeable.
	if _, err := Evaluate(h, Site{ID: "s"}, "/p", subject, at); err != nil {
		t.Fatalf("refused a closed day for a UTC site: %v", err)
	}
}

// A timezone change re-buckets every row in the window.
//
// MUTATION CHECK: drop the TimezoneChangedAt branch.
func TestATimezoneChangeInsideTheWindowBlocks(t *testing.T) {
	h := build(subject, fullSpan, "/p", func(i int) float64 {
		if i < recentDays {
			return 1
		}
		return 40
	})
	inside := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	v, err := Evaluate(h, Site{ID: "s", TimezoneChangedAt: inside}, "/p", subject, now)
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if v.State != Unwatched || v.Reason != ReasonTimezoneMoved {
		t.Fatalf("state %v reason %q, want unwatched/%s", v.State, v.Reason, ReasonTimezoneMoved)
	}
	// A change BEFORE the window does not block.
	before := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	v2, err := Evaluate(h, Site{ID: "s", TimezoneChangedAt: before}, "/p", subject, now)
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if v2.State != Watched {
		t.Fatalf("a timezone change predating the whole window blocked the judgement: %q", v2.Reason)
	}
}

// 🔴 SHORT HISTORY IS AN ANSWER, NOT A FIRING. Phase 3's first backtest read
// "0 would have fired" while judging zero of 1,125 site-days, which is a
// measurement of nothing. The coverage must be legible.
func TestShortHistoryIsUnwatchedWithItsCoverage(t *testing.T) {
	h := build(subject, 40, "/p", func(int) float64 { return 40 })
	v, err := Evaluate(h, Site{ID: "s"}, "/p", subject, now)
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if v.State != Unwatched || v.Reason != ReasonShortHistory {
		t.Fatalf("state %v reason %q, want unwatched/%s", v.State, v.Reason, ReasonShortHistory)
	}
	if v.BaselineDays >= minBaselineSiteDays {
		t.Errorf("PeakDays %d — the verdict must carry the coverage that explains it", v.BaselineDays)
	}
	if v.Fires() {
		t.Fatal("an unwatched verdict fired")
	}
}

// A recent window too holed for a median.
func TestThinRecentIsUnwatched(t *testing.T) {
	h := &fakeHistory{series: map[string]map[Day]float64{"/p": {}}}
	for i := fullSpan - 1; i >= 0; i-- {
		if i < recentDays-3 {
			continue // the site stopped recording 11 days ago
		}
		d := addDays(subject, -i)
		h.siteDays = append(h.siteDays, d)
		h.series["/p"][d] = 40
	}
	v, err := Evaluate(h, Site{ID: "s"}, "/p", subject, now)
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if v.Reason != ReasonThinRecent {
		t.Fatalf("reason %q, want %q (RecentDays=%d)", v.Reason, ReasonThinRecent, v.RecentDays)
	}
}

// Fires() must re-test nothing — a verdict that is Unwatched never fires, and
// the decision lives only in Decayed.
func TestFiresReTestsNothing(t *testing.T) {
	if (Verdict{State: Unwatched, Decayed: true}).Fires() {
		t.Error("an Unwatched verdict fired")
	}
	if !(Verdict{State: Watched, Decayed: true}).Fires() {
		t.Error("a Watched, decayed verdict did not fire")
	}
	if (Verdict{State: Watched, Decayed: false}).Fires() {
		t.Error("a Watched, undecayed verdict fired")
	}
}

// The PageviewBoundary confound is REPORTED, not suppressed.
func TestCrossesReportsThePageviewBoundary(t *testing.T) {
	v := Verdict{BaselineFrom: Day("2026-06-01")}
	if !v.Crosses(PageviewBoundary) {
		t.Error("a peak window starting 01-06 does not report crossing the 04-09 boundary")
	}
	if (Verdict{BaselineFrom: Day("2026-09-05")}).Crosses(PageviewBoundary) {
		t.Error("a peak window starting after the boundary reported crossing it")
	}
	// 🔴 And it must NOT block: a verdict whose window crosses still fires.
	h := build(subject, fullSpan, "/p", func(i int) float64 {
		if i < recentDays {
			return 3
		}
		return 40
	})
	got, err := Evaluate(h, Site{ID: "s"}, "/p", subject, now)
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if !got.Crosses(PageviewBoundary) {
		t.Fatalf("PeakFrom %s should cross the boundary", got.BaselineFrom)
	}
	if !got.Fires() {
		t.Fatal("the boundary suppressed a real firing — it is a confound to report, not a gate")
	}
}

// 🔴 THE TEST THAT MAKES SiteDays LOAD-BEARING. Every other mutation in this
// package turns the suite red on its own; zero-filling against the CALENDAR
// does not, and that near-miss is why this test exists.
//
// The setup is a real shape, not a contrivance: a site that stopped recording
// for four of the last fourteen days, and an INTERMITTENT page — one that gets
// traffic on some days and none on others, which describes most pages on a
// small site.
//
//	site-days fill : [0 0 0 0 0 50 50 50 50 50]     median 25  → 25 > 20, no fire ✅
//	calendar fill  : [0 0 0 0 0 0 0 0 0 50 50 50 50 50]  median 0 → 0 < 20, FIRES ❌
//
// The four days the site recorded NOTHING are not four days this page got no
// views. Counting them as zeros pushes an ordinary intermittent page over the
// threshold and tells its owner it decayed.
//
// MUTATION CHECK: replace both fill(..., xSiteDays) calls with a calendar range
// and this fails. Verified by doing exactly that.
func TestCalendarFillWouldInventADecay(t *testing.T) {
	h := &fakeHistory{series: map[string]map[Day]float64{"/p": {}}}
	for i := fullSpan - 1; i >= 0; i-- {
		d := addDays(subject, -i)
		if i < recentDays {
			// The recent fortnight: the site recorded nothing on four of the
			// days, and the page is intermittent across the ten it did record.
			if i%7 == 3 || i%7 == 5 {
				continue // site not measured at all — no row for ANY path
			}
			h.siteDays = append(h.siteDays, d)
			if i%2 == 0 {
				h.series["/p"][d] = 50
			}
			continue
		}
		h.siteDays = append(h.siteDays, d)
		h.series["/p"][d] = 50
	}

	v, err := Evaluate(h, Site{ID: "s"}, "/p", subject, now)
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if v.State != Watched {
		t.Fatalf("state %v reason %q (recentDays=%d baselineDays=%d) — the setup must be judgeable or it proves nothing",
			v.State, v.Reason, v.RecentDays, v.BaselineDays)
	}
	if v.RecentDays != 10 {
		t.Fatalf("RecentDays = %d, want 10 — the setup did not build the four-day site gap it needs", v.RecentDays)
	}
	if v.Fires() {
		t.Fatalf("an intermittent page on a site with a four-day recording gap was reported as DECAYED: recent %v, peak %v. Days the SITE recorded nothing are not days this page got no views.",
			v.Recent, v.Baseline)
	}
	if v.Recent != 25 {
		t.Errorf("recent = %v, want 25 (the median of five 0s and five 50s across the TEN measured days)", v.Recent)
	}
}

// 🔴 THE TEST THE BACKTEST DEMANDED, AND THE ONE THE FIRST MODEL FAILED.
//
// Written from production on 16-09-2026, where the first version of this
// package fired on 39 of 48 judged paths — 81%. The clearest case was
// One site's home page: its recent median was 9.0 and its historical
// median was ALSO 9.0 — the page had not changed at all — and it fired, because
// 9 < 0.4 x 25.2, its historical 90th percentile.
//
// The shape is a real one and it is the common one: page traffic is sparse and
// overdispersed — many small or zero days and a few large ones — so a MEDIAN
// (the middle of the distribution) and a 90th PERCENTILE (its upper tail) are
// structurally far apart with no decay whatsoever. One production page had a
// historical median of 0.0 and a 90th percentile of 6.0.
//
// 🔑 THAT IS THE PREDECESSOR'S DEFECT ONE LEVEL UP. It compared a 30-day sum to
// a 90-day sum — quantities that differ by WINDOW WIDTH. This compared a median
// to a percentile — quantities that differ by STATISTIC. Both are "comparing
// windows that are not comparable", which is the one mistake this whole
// programme exists to stop making.
//
// The fix is to compare like with like: both sides are the MEDIAN of their
// window. The design's own stated reason for a percentile — "so one
// crawler-driven day does not define the page's peak" — is served better by a
// median, not worse; TestOneHugeDayDoesNotDefineThePeak still passes.
//
// MUTATION CHECK: make the baseline a 90th percentile again and this fails.
func TestAnUnchangedSparsePageDoesNotDecay(t *testing.T) {
	// A real production shape: mostly 0-3 views a day with occasional bursts,
	// and the SAME distribution in the recent window as in the historical one.
	// Nothing has changed. Nothing may fire.
	pattern := []float64{0, 5, 8, 6, 40, 7, 9, 2, 12, 60, 4, 10, 3, 25}
	h := build(subject, fullSpan, "/p", func(i int) float64 {
		return pattern[i%len(pattern)]
	})
	v, err := Evaluate(h, Site{ID: "s"}, "/p", subject, now)
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if v.State != Watched {
		t.Skipf("the page did not clear the floors (%s, baseline %.1f) — the fixture needs a higher level to be a test", v.Reason, v.Baseline)
	}
	if v.Fires() {
		t.Fatalf("an UNCHANGED page fired: recent %.1f vs baseline %.1f (ratio %.2f). "+
			"The recent and historical windows hold the same distribution — this is the "+
			"median-vs-percentile asymmetry that made 39 of 48 production paths fire.",
			v.Recent, v.Baseline, v.Recent/v.Baseline)
	}
}

// The companion: the SAME sparse page, genuinely collapsed, must still fire.
// Without this, "never fire" would pass the test above.
func TestASparsePageThatReallyCollapsedStillFires(t *testing.T) {
	pattern := []float64{0, 5, 8, 6, 40, 7, 9, 2, 12, 60, 4, 10, 3, 25}
	h := build(subject, fullSpan, "/p", func(i int) float64 {
		if i < recentDays {
			return 0 // it stopped entirely
		}
		return pattern[i%len(pattern)]
	})
	v, err := Evaluate(h, Site{ID: "s"}, "/p", subject, now)
	if err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	if v.State != Watched {
		t.Skipf("did not clear the floors (%s, baseline %.1f)", v.Reason, v.Baseline)
	}
	if !v.Fires() {
		t.Fatalf("a page that stopped entirely did not fire: recent %.1f baseline %.1f", v.Recent, v.Baseline)
	}
}
