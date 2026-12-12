// Package pagedecay decides whether ONE page on ONE site has decayed: whether
// its recent daily pageviews have fallen far below what that page used to do.
//
// ══════════════════════════════════════════════════════════════════════════
// 🔴 ITS PREDECESSOR WAS WRONG BY CONSTRUCTION, NOT MISTUNED.
// ══════════════════════════════════════════════════════════════════════════
// The deleted decaychecker (e616895, removed in 6740bdb) computed:
//
//	peak    = COUNT(*) over the 90-day window [NOW()-120d, NOW()-30d)  HAVING >= 20
//	current = COUNT(*) over the 30-day window [NOW()-30d,  NOW()]
//	decay%  = ROUND((1 - current/peak) * 100)   fires when current < peak * 0.6
//
// A PERFECTLY FLAT page scores current = peak/3, i.e. 66.7% "decay", against a
// threshold of 60% — forever, on every page of every site. Every percentage it
// displayed was inflated about threefold. It was comparing a 30-day count to a
// 90-day count as though they were the same quantity.
//
// Four properties fix that, each one aimed at a specific mistake:
//
//  1. BOTH SIDES ARE PER-DAY QUANTITIES, so there is no window-width ratio left
//     to get wrong. This is the one that killed the predecessor.
//  2. BOTH SIDES ARE THE SAME STATISTIC — the MEDIAN of their window. See the
//     comment on Verdict.Baseline: comparing a median to a 90th percentile fires
//     on pages that have not changed at all, which is the predecessor's mistake
//     one level up.
//  3. A median, not a sum or a last value, so one quiet day cannot fire it and
//     one crawler-driven day cannot define what the page used to do.
//  4. The history requirement is measured IN THE ROLLUP, never in raw events.
//     Raw events purge per-site and by partition drop, so a peak read from them
//     silently means "peak within retention" — a different question per site and
//     a moving one over time. That is the whole reason page_daily exists.
//
// Unwatched is a FIRST-CLASS ANSWER rather than an error: on a corpus this
// young most paths cannot be judged, and a detector that reports "0 fired"
// while judging nothing is indistinguishable from a safe one. The coverage is
// always reported beside the count.
//
// It has no Postgres dependency on purpose — Docker does not run on the machine
// this is developed on, so a package that needs a database is a package with no
// local tests.
package pagedecay

import (
	"errors"
	"fmt"
	"sort"
	"time"
)

// Day is a site-local calendar day, YYYY-MM-DD. A distinct type from time.Time
// because every comparison here is between calendar days, never instants, and
// mixing the two is how the predecessor came to judge a day on the database's
// clock.
type Day string

// State is the top-level answer.
type State int

const (
	// Unwatched: not enough history in page_daily to judge this path. It is an
	// ANSWER, not a failure, and it is what most paths return today.
	Unwatched State = iota
	Watched
)

func (s State) String() string {
	if s == Watched {
		return "watched"
	}
	return "unwatched"
}

// Reasons a path is Unwatched. Exported so a UI and the backtest can count them
// without matching on prose.
const (
	// ReasonShortHistory: the peak window does not contain enough days on which
	// the SITE recorded anything at all.
	ReasonShortHistory = "short_history"
	// ReasonThinRecent: the recent window is too holed for a median to mean
	// anything.
	ReasonThinRecent = "thin_recent"
	// ReasonQuietPage: the page's baseline is below the floor. A page nobody
	// read cannot decay, and saying it did is noise.
	ReasonQuietPage = "quiet_page"
	// ReasonTimezoneMoved: a site timezone change re-buckets every page_daily
	// row, so a window containing one is comparing two different bucketings.
	ReasonTimezoneMoved = "timezone_changed"
)

// Model constants. Each earns its place; see the design document §5.1.
const (
	// recentDays: the median of the last 14 closed site-local days. Two weeks
	// spans both weekend shapes, so a page with a weekday-heavy audience is not
	// judged on a sample that is all Saturdays.
	recentDays = 14
	// baselineDays: the 90 closed days BEFORE the recent window. Long enough
	// that a seasonal page has its season inside it.
	baselineDays = 90
	// decayRatio: recent must be below this fraction of the baseline. 0.4 is a
	// 60% fall, which is the same magnitude the predecessor claimed to test for
	// — its threshold was never the defect, its arithmetic was.
	decayRatio = 0.4
	// minBaseline floors the BASELINE, in pageviews per day. Below it the
	// numbers cannot carry a judgement: a page whose typical day was 3 views and
	// is now 1 has not decayed in any sense a person would act on.
	minBaseline = 5.0
	// minBaselineSiteDays: how many days in the baseline window must be days the
	// SITE recorded something. Below this the median is computed over too few
	// points to mean anything.
	minBaselineSiteDays = 60
	// minRecentSiteDays: the same for the recent window.
	minRecentSiteDays = 10
)

// PageviewBoundary is the day the tracker changed what counts as a pageview
// (migration 177 / tracker v1.2.0, 04-09-2026): a document that loads hidden is
// not counted until it is shown, and only a PATH change is a navigation — a
// `?query=` or `#hash` rewrite no longer is.
//
// ══════════════════════════════════════════════════════════════════════════
// ⚠️ IT IS A REAL CONFOUND FOR THIS DETECTOR AND IT IS NOT BLOCKED. HERE IS WHY.
// ══════════════════════════════════════════════════════════════════════════
// Pageviews stepped DOWN at that instant on single-page sites — 32% of the
// Pulse marketing site's own pageviews had been `?metric=` rewrites. A peak
// window reaching before this date, compared against a recent window after it,
// is comparing two different instruments, which is the exact failure class that
// killed the predecessor.
//
// It is nevertheless NOT a blocking condition, and the arithmetic is worth
// stating PRECISELY because the first version of this comment overstated it.
//
// ⚠️ THE ONE STEP-DOWN ACTUALLY MEASURED IN THIS ESTATE IS 32%, AND IT IS ONE
// SITE'S. It is the share of pulse.ciphera.net's own pageviews that had been
// `?metric=` rewrites (the 04-09 rebuild). It is NOT a fleet-wide maximum, and
// nothing here establishes one.
//
// At that magnitude the boundary leaves recent ≈ 0.68 × baseline, and this
// detector fires below 0.4 × baseline — so on a site like that one the
// instrument change ALONE cannot produce a firing; it would need a further ~40%
// real decline on top. A heavier single-page app is not excluded by anything
// measured.
//
// 🔑 WHICH IS EXACTLY WHY IT IS REPORTED PER FIRING RATHER THAN ARGUED AWAY. A
// bound nobody established is not a reason to stop looking; Crosses() makes each
// verdict carry the fact, so a reader can weigh it against the page in front of
// them instead of trusting a number borrowed from a different site.
//
// 🔴 What it does mean is that a number produced from a window crossing this
// date must be REPORTED WITH THAT FACT. cmd/backtest-page-decay counts how many
// firings have a peak window reaching before it, and Crosses() is what it asks.
// Do not delete this because nothing branches on it — being reported IS the use.
const PageviewBoundary = "2026-09-04"

// ErrOpenDay is returned for a day that has not closed in the site's own
// timezone. The predecessor judged partial days; here that is an error.
var ErrOpenDay = errors.New("pagedecay: refusing to judge a window that has not closed in the site's timezone")

// Site is everything this package needs. Deliberately not database.Site.
type Site struct {
	ID       string
	Timezone string // IANA name; "" is treated as UTC
	// TimezoneChangedAt is the instant of the most recent site_timezone_changed
	// audit entry, or the zero time.
	TimezoneChangedAt time.Time
}

// DayCount is one closed site-local day's pageview count for one path.
type DayCount struct {
	Day       Day
	Pageviews float64
}

// History supplies the rollup. An interface, not a *database.Client, so every
// test in this package runs against hand-built history and needs no Postgres.
type History interface {
	// PathSeries returns the path's page_daily rows in [from, to] inclusive,
	// oldest first. Days with no row are simply absent — the caller decides what
	// absence means, and that decision is the subtle part of this package.
	PathSeries(siteID, path string, from, to Day) ([]DayCount, error)
	// SiteDays returns the days in [from, to] on which the SITE has at least one
	// page_daily row of any path.
	//
	// 🔑 THIS IS WHAT MAKES A ZERO DISTINGUISHABLE FROM A GAP, and it is the
	// difference between a model that works and one that cannot. A day the site
	// was measured but this path got no views is a real ZERO for the path and
	// belongs in the percentile. A day the site recorded nothing at all — the
	// aggregator had not reached it, or nobody visited — is a GAP and must not
	// be counted as the path scoring zero. page_daily alone cannot tell them
	// apart from one path's rows, which is why the site's own day coverage is
	// read, and it is read from THE SAME TABLE so the rule "computed within the
	// rollup and nowhere else" still holds.
	SiteDays(siteID string, from, to Day) ([]Day, error)
}

// Verdict is the whole answer with its working shown, so it can be argued with
// rather than trusted.
type Verdict struct {
	State  State
	Reason string // why Unwatched, in words a UI can show. "" when Watched.
	Path   string
	Day    Day // the last CLOSED day of the recent window

	Recent float64 // median of the recent window's daily counts
	// Baseline is the median of the BASELINE window's daily counts — the same
	// statistic as Recent, over the earlier window.
	//
	// ══════════════════════════════════════════════════════════════════════
	// 🔴 IT WAS A 90th PERCENTILE AND IT WAS CALLED `Peak`, AND THAT FIRED ON
	//    39 OF 48 JUDGED PRODUCTION PATHS — 81%.
	// ══════════════════════════════════════════════════════════════════════
	// Measured 16-09-2026 against all of production. The clearest case:
	// One site's home page had a recent median of 9.0 and a historical
	// median of ALSO 9.0 — unchanged — and fired because 9 < 0.4 x 25.2, its
	// historical 90th percentile. Another page had a historical median of 0.0
	// and a 90th percentile of 6.0.
	//
	// Page traffic is SPARSE AND OVERDISPERSED — many zero or small days, a few
	// large ones — so the middle of the distribution and its upper tail sit far
	// apart with no decay whatsoever. Comparing one to the other is comparing
	// two different quantities, which is the predecessor's defect exactly: it
	// compared a 30-day SUM to a 90-day SUM, quantities that differ by window
	// width. This differed by STATISTIC. Same mistake, one level up.
	//
	// 🔑 The design's stated reason for a percentile (§5.1, "so one crawler-
	// driven day does not define the page's peak") is served BETTER by a median,
	// not worse — TestOneHugeDayDoesNotDefineThePeak still passes.
	//
	// It is named Baseline rather than Peak because it is not a peak, and a
	// field whose name contradicts its contents is the kind of artifact this
	// programme keeps paying for.
	Baseline float64

	RecentDays   int // days in the recent window the site was measured on
	BaselineDays int // days in the baseline window the site was measured on

	Decayed bool

	// BaselineFrom/BaselineTo bound the earlier window, so a reader can check
	// whether it crosses PageviewBoundary without re-deriving the arithmetic.
	BaselineFrom Day
	BaselineTo   Day
}

// Fires is true when this verdict would justify telling somebody.
//
// 🔴 IT RE-TESTS NOTHING. Evaluate has already made the decision and written it
// to Decayed; this reads that one field. Writing `v.Decayed && v.Peak >= minPeak`
// here would put the peak floor in TWO places, and Phase 3 measured exactly what
// that costs: a mutation deleting a rule from Evaluate left the whole suite
// green because a duplicate copy in Fires() covered for it. One rule, one home.
func (v Verdict) Fires() bool {
	return v.State == Watched && v.Decayed
}

// Crosses reports whether this verdict's BASELINE window reaches before `boundary`.
// Used to report the PageviewBoundary confound beside a number rather than to
// suppress anything — see the comment on PageviewBoundary.
func (v Verdict) Crosses(boundary string) bool {
	return string(v.BaselineFrom) < boundary
}

// Evaluate judges ONE path on ONE site as of `day`, the last closed day of the
// recent window.
//
// `now` is a parameter and not time.Now() so the "has this day closed" test is
// itself testable at every hour, in every timezone, across a DST boundary.
func Evaluate(hist History, site Site, path string, day Day, now time.Time) (Verdict, error) {
	loc, err := loadLocation(site.Timezone)
	if err != nil {
		return Verdict{}, err
	}
	if _, err := parseDay(day); err != nil {
		return Verdict{}, err
	}

	// The subject day must be strictly before the site's CURRENT local day —
	// both sides resolved in the site's own clock, which is also what proves the
	// day is not the server's or the database's.
	today := now.In(loc).Format(dayLayout)
	if string(day) >= today {
		return Verdict{}, fmt.Errorf("%w: %s is not before %s in %s", ErrOpenDay, day, today, loc)
	}

	recentFrom := addDays(day, -(recentDays - 1))
	baselineTo := addDays(recentFrom, -1)
	baselineFrom := addDays(baselineTo, -(baselineDays - 1))

	v := Verdict{Path: path, Day: day, BaselineFrom: baselineFrom, BaselineTo: baselineTo}

	// A timezone change re-buckets every row in the window, so the two halves
	// are not comparable. Checked FIRST because it disqualifies regardless of
	// how much history there is.
	if !site.TimezoneChangedAt.IsZero() {
		changed := site.TimezoneChangedAt.In(loc).Format(dayLayout)
		if changed >= string(baselineFrom) {
			v.Reason = ReasonTimezoneMoved
			return v, nil
		}
	}

	baselineSiteDays, err := hist.SiteDays(site.ID, baselineFrom, baselineTo)
	if err != nil {
		return Verdict{}, err
	}
	v.BaselineDays = len(baselineSiteDays)
	recentSiteDays, err := hist.SiteDays(site.ID, recentFrom, day)
	if err != nil {
		return Verdict{}, err
	}
	v.RecentDays = len(recentSiteDays)

	if v.BaselineDays < minBaselineSiteDays {
		v.Reason = ReasonShortHistory
		return v, nil
	}
	if v.RecentDays < minRecentSiteDays {
		v.Reason = ReasonThinRecent
		return v, nil
	}

	baselineSeries, err := hist.PathSeries(site.ID, path, baselineFrom, baselineTo)
	if err != nil {
		return Verdict{}, err
	}
	recentSeries, err := hist.PathSeries(site.ID, path, recentFrom, day)
	if err != nil {
		return Verdict{}, err
	}

	// Zero-fill against the SITE's measured days, never against the calendar.
	// A day the site was not measured on contributes nothing at all.
	baselineValues := fill(baselineSeries, baselineSiteDays)
	recentValues := fill(recentSeries, recentSiteDays)

	// 🔴 THE SAME STATISTIC ON BOTH SIDES. See Verdict.Baseline for what the
	// alternative cost: a 90th percentile here fired on 81% of judged production
	// paths, including pages whose two windows held identical medians.
	v.Baseline = median(baselineValues)
	v.Recent = median(recentValues)

	if v.Baseline < minBaseline {
		v.Reason = ReasonQuietPage
		return v, nil
	}

	v.State = Watched
	v.Decayed = v.Recent < decayRatio*v.Baseline
	return v, nil
}

// fill turns a sparse series into one value per MEASURED site-day: a present
// row contributes its count, an absent one contributes a real zero.
func fill(series []DayCount, siteDays []Day) []float64 {
	byDay := make(map[Day]float64, len(series))
	for _, d := range series {
		byDay[d.Day] = d.Pageviews
	}
	out := make([]float64, 0, len(siteDays))
	for _, d := range siteDays {
		out = append(out, byDay[d]) // missing == 0, which is the point
	}
	return out
}

// ─── the model's arithmetic, each piece separately testable ────────────────

// median of a copy; the caller's slice is never reordered.
func median(in []float64) float64 {
	if len(in) == 0 {
		return 0
	}
	v := append([]float64(nil), in...)
	sort.Float64s(v)
	n := len(v)
	if n%2 == 1 {
		return v[n/2]
	}
	return (v[n/2-1] + v[n/2]) / 2
}

// ─── day arithmetic ────────────────────────────────────────────────────────

const dayLayout = "2006-01-02"

func parseDay(d Day) (time.Time, error) {
	t, err := time.Parse(dayLayout, string(d))
	if err != nil {
		return time.Time{}, fmt.Errorf("pagedecay: %q is not a YYYY-MM-DD day: %w", d, err)
	}
	return t, nil
}

// addDays walks calendar days in UTC, which is correct BECAUSE these are
// calendar days and not instants: a Day carries no time of day, so no DST
// transition can shift it. Resolving them in the site's location instead would
// introduce exactly the hour-of-day arithmetic this type exists to avoid.
func addDays(d Day, n int) Day {
	t, err := time.Parse(dayLayout, string(d))
	if err != nil {
		return d
	}
	return Day(t.AddDate(0, 0, n).Format(dayLayout))
}

func loadLocation(tz string) (*time.Location, error) {
	if tz == "" {
		return time.UTC, nil
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, fmt.Errorf("pagedecay: unknown site timezone %q: %w", tz, err)
	}
	return loc, nil
}
