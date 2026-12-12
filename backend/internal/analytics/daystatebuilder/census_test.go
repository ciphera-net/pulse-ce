package daystatebuilder

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/analytics/daystate"
)

// freshMeta is a day built after its own close, under the current tz and definition, with no marker
// above it: IsStale says fresh and the built-open rule does not apply.
func freshMeta(day time.Time, loc *time.Location) MetaSnapshot {
	_, end := localDayBounds(day, loc)
	return MetaSnapshot{Exists: true, BuiltLSN: 100, TZ: loc.String(), DefHash: daystate.DefHash(), BuiltAt: end.Add(time.Minute), Generation: 1}
}

// fleet1410 is the 14-10-2026 shape: a recently viewed busy site whose open day the builder keeps
// rebuilding, and a second site with one closed day that is stale (a marker above its build) and
// never gets rebuilt, because every build of it fails. openAge is how old the busy site's open-day
// build is at this sweep: past OpenDayDebounce it is stale (the sweep plans it), inside it it is
// debounced (the sweep falls through to the stuck site).
func fleet1410(t *testing.T, stuckDay time.Time, stuckBuiltAt time.Time, openAge func(now time.Time) time.Duration) Deps {
	t.Helper()
	return Deps{
		Sites: []SiteSchedulingInput{
			{SiteID: "a-busy", TZ: "UTC", RecentlyViewed: true},
			{SiteID: "b-stuck", TZ: "UTC"},
		},
		OpenDayEnabled: true,
		Params:         SchedulingParams{RecentClosedDays: 5, BackfillDays: 90},
		StatusFn: func(ctx context.Context, siteID string, days []time.Time, loc *time.Location, now time.Time) ([]DayStatus, error) {
			today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc)
			out := make([]DayStatus, 0, len(days))
			for _, d := range days {
				st := DayStatus{Day: d, Settling: daystate.IsSettling(d, loc, now), Meta: freshMeta(d, loc)}
				switch {
				case siteID == "a-busy" && d.Equal(today):
					st.Meta.BuiltAt = now.Add(-openAge(now))
					st.MarkerLSN = st.Meta.BuiltLSN + 1
				case siteID == "b-stuck" && d.Equal(stuckDay):
					st.Meta.BuiltAt = stuckBuiltAt
					st.MarkerLSN = st.Meta.BuiltLSN + 1
				}
				out = append(out, st)
			}
			return out, nil
		},
		EstimateFn:  func(ctx context.Context, siteID string, s, e time.Time) (uint64, error) { return 100, nil },
		WatermarkFn: func(ctx context.Context) (uint64, time.Time, error) { return 200, time.Time{}, nil },
	}
}

// planOldest is what sweepOnce published as pulse_daystate_oldest_stale_seconds before 15-10-2026:
// the oldest non-fresh day of the ONE site the sweep planned, measured from its previous build.
func planOldest(t *testing.T, deps Deps) time.Duration {
	t.Helper()
	plan, err := BuildPlan(context.Background(), deps)
	if err != nil {
		t.Fatalf("BuildPlan: %v", err)
	}
	if plan == nil {
		return 0
	}
	now := deps.Now()
	var oldest time.Duration
	for day, reason := range plan.Reasons {
		if reason == StaleReasonFresh {
			continue
		}
		d, _ := time.ParseInLocation("2006-01-02", day, plan.Loc)
		last, built := plan.LastBuiltAt[day]
		if age := staleAge(last, built, d, plan.Loc, now); age > oldest {
			oldest = age
		}
	}
	return oldest
}

// TestOldestStaleIsFleetWideAndHoldsOnAStuckDay proves the 14-10 cause and the fix. A sweep's plan is
// one site: while the busy site's open day alternates stale/debounced, the plan alternates between it
// (~35 s) and the stuck day (~48 h since its last build), so the old gauge was above 900 s on every
// other sweep only and `for: 5m` never held. The census sees both sites on every pass: the stuck day's
// stale time grows without a single dip, and is above 900 s on every census from minute 15.
func TestOldestStaleIsFleetWideAndHoldsOnAStuckDay(t *testing.T) {
	t0 := time.Date(2026, 10, 14, 9, 25, 0, 0, time.UTC)
	stuckDay := time.Date(2026, 10, 9, 0, 0, 0, 0, time.UTC) // 5 days ago: TierRecentClosed, settled
	stuckBuiltAt := t0.Add(-48*time.Hour - 36*time.Minute)   // its last good build, ~175,000 s before
	clock := t0
	deps := fleet1410(t, stuckDay, stuckBuiltAt, func(now time.Time) time.Duration {
		if (now.Sub(t0)/(30*time.Second))%2 == 0 {
			return 35 * time.Second // stale: the sweep plans the open day
		}
		return 10 * time.Second // debounced: the sweep falls through to the stuck site
	})
	deps.Now = func() time.Time { return clock }

	tracker := newStaleTracker()
	var planAbove, planRun, planLongestRun int
	for step := 0; step <= 50; step++ { // 25 minutes, a reading every 30 s
		clock = t0.Add(time.Duration(step) * 30 * time.Second)

		// The old derivation flaps.
		if planOldest(t, deps) > 900*time.Second {
			planAbove++
			planRun++
			if planRun > planLongestRun {
				planLongestRun = planRun
			}
		} else {
			planRun = 0
		}

		days, err := Census(context.Background(), deps)
		if err != nil {
			t.Fatalf("Census: %v", err)
		}
		sum := tracker.observe(days, clock)
		elapsed := clock.Sub(t0)
		if got := sum.Oldest[StaleReasonMarker]; got != elapsed {
			t.Fatalf("step %d: oldest marker-stale = %v, want %v (the stuck day, stale since the first census)", step, got, elapsed)
		}
		if sum.OldestDay.SiteID != "b-stuck" && elapsed > time.Minute {
			t.Fatalf("step %d: oldest day is %s %s, want b-stuck", step, sum.OldestDay.SiteID, sum.OldestDay.Day.Format("2006-01-02"))
		}
		if elapsed >= 15*time.Minute && sum.Oldest[StaleReasonMarker] < 900*time.Second {
			t.Fatalf("step %d: oldest %v fell under 900 s while the day was still stuck", step, sum.Oldest[StaleReasonMarker])
		}
	}
	if planLongestRun > 1 || planAbove < 20 {
		t.Fatalf("the per-plan gauge no longer flaps (above 900 s on %d of 51 sweeps, longest run %d): this test lost the 14-10 shape it reproduces", planAbove, planLongestRun)
	}
}

// TestCensusSkipsTheOpenDayOfASiteNobodyViews: the builder never builds a site's open day unless the
// site was viewed recently, so the census must not count it either, or every quiet site would read as
// stale since its midnight forever. Same gating as BuildPlan (siteCandidateDays).
func TestCensusSkipsTheOpenDayOfASiteNobodyViews(t *testing.T) {
	now := time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)
	today := time.Date(2026, 10, 15, 0, 0, 0, 0, time.UTC)
	deps := Deps{
		Sites:          []SiteSchedulingInput{{SiteID: "quiet", TZ: "UTC", RecentlyViewed: false}},
		Now:            func() time.Time { return now },
		OpenDayEnabled: true,
		Params:         SchedulingParams{RecentClosedDays: 5, BackfillDays: 90},
		StatusFn: func(ctx context.Context, siteID string, days []time.Time, loc *time.Location, now time.Time) ([]DayStatus, error) {
			out := make([]DayStatus, 0, len(days))
			for _, d := range days {
				st := DayStatus{Day: d, Meta: freshMeta(d, loc)}
				if d.Equal(today) {
					st.Meta = MetaSnapshot{} // never built: no_meta if anyone asked
				}
				out = append(out, st)
			}
			return out, nil
		},
	}
	days, err := Census(context.Background(), deps)
	if err != nil {
		t.Fatalf("Census: %v", err)
	}
	if len(days) != 0 {
		t.Fatalf("census found %d stale days (first %s %s), want 0: an unviewed site's open day is not the builder's work", len(days), days[0].Day.Format("2006-01-02"), days[0].Reason)
	}
	deps.Sites[0].RecentlyViewed = true
	if days, _ = Census(context.Background(), deps); len(days) != 1 || days[0].Reason != StaleReasonNoMeta || days[0].Tier != TierOpenDay {
		t.Fatalf("viewed: census = %+v, want the open day, no_meta", days)
	}
}

// TestStaleTimeIsNotTimeSinceLastBuild: a deploy that changes the definition makes every day stale at
// once, and a day built 30 days ago is not 30 days late: it has been stale since the census first saw
// it. Same for a never-built closed day the census meets for the first time (a new site's history).
// Without the tracker's cap the def_hash series would read 30 days the moment a deploy lands.
func TestStaleTimeIsNotTimeSinceLastBuild(t *testing.T) {
	t0 := time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)
	loc := time.UTC
	old := time.Date(2026, 9, 1, 0, 0, 0, 0, loc)
	neverBuilt := time.Date(2026, 10, 10, 0, 0, 0, 0, loc)
	census := []StaleDay{
		{SiteID: "s", Day: old, Loc: loc, Tier: TierBackfill, Reason: StaleReasonDefHash, Built: true, LastBuiltAt: old.Add(25 * time.Hour)},
		{SiteID: "s", Day: neverBuilt, Loc: loc, Tier: TierRecentClosed, Reason: StaleReasonNoMeta},
	}
	tr := newStaleTracker()
	if sum := tr.observe(census, t0); sum.Oldest[StaleReasonDefHash] != 0 || sum.Oldest[StaleReasonNoMeta] != 0 {
		t.Fatalf("first sight: %v, want 0 for both", sum.Oldest)
	}
	sum := tr.observe(census, t0.Add(10*time.Minute))
	if sum.Oldest[StaleReasonDefHash] != 10*time.Minute || sum.Oldest[StaleReasonNoMeta] != 10*time.Minute {
		t.Fatalf("after 10 min: %v, want 10m for both (not 44 days / 4.5 days since the last build or close)", sum.Oldest)
	}
	if sum.StaleDays != 2 {
		t.Fatalf("stale days = %d, want 2", sum.StaleDays)
	}

	// The open day rebuilt every ~30 s stays near its build age however long the census has seen it.
	open := StaleDay{SiteID: "v", Day: time.Date(2026, 10, 15, 0, 0, 0, 0, loc), Loc: loc, Tier: TierOpenDay, Reason: StaleReasonMarker, Built: true}
	tr = newStaleTracker()
	for i := 0; i <= 30; i++ {
		now := t0.Add(time.Duration(i) * time.Minute)
		open.LastBuiltAt = now.Add(-35 * time.Second)
		if got := tr.observe([]StaleDay{open}, now).Oldest[StaleReasonMarker]; i > 0 && got != 35*time.Second {
			t.Fatalf("minute %d: open day %v, want 35s (time since its build)", i, got)
		}
	}
}

// TestStaleEpisodeEndsWhenTheDayIsFresh: a census that finds a day fresh ends its episode, so the
// next time it is stale its clock starts again.
func TestStaleEpisodeEndsWhenTheDayIsFresh(t *testing.T) {
	t0 := time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)
	d := StaleDay{SiteID: "s", Day: time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC), Loc: time.UTC, Reason: StaleReasonMarker, Built: true, LastBuiltAt: t0.Add(-72 * time.Hour)}
	tr := newStaleTracker()
	tr.observe([]StaleDay{d}, t0)
	if got := tr.observe([]StaleDay{d}, t0.Add(20*time.Minute)).Oldest[StaleReasonMarker]; got != 20*time.Minute {
		t.Fatalf("stale for 20 min: %v", got)
	}
	tr.observe(nil, t0.Add(21*time.Minute)) // built: fresh
	tr.observe([]StaleDay{d}, t0.Add(22*time.Minute))
	if got := tr.observe([]StaleDay{d}, t0.Add(25*time.Minute)).Oldest[StaleReasonMarker]; got != 3*time.Minute {
		t.Fatalf("second episode: %v, want 3m", got)
	}
}

// TestCensusSummaryPublishesEveryReason: each non-fresh reason gets a value, and a reason whose last
// day was rebuilt goes back to 0 instead of keeping its old age.
func TestCensusSummaryPublishesEveryReason(t *testing.T) {
	CensusSummary{StaleDays: 3, Oldest: map[StaleReason]time.Duration{StaleReasonMarker: 20 * time.Minute, StaleReasonDefHash: time.Hour}}.publish()
	if got := testutil.ToFloat64(OldestStaleSeconds.WithLabelValues("marker")); got != 1200 {
		t.Fatalf("marker = %v, want 1200", got)
	}
	if got := testutil.ToFloat64(StaleDays); got != 3 {
		t.Fatalf("stale days = %v, want 3", got)
	}
	CensusSummary{Oldest: map[StaleReason]time.Duration{}}.publish()
	for _, r := range ReasonKinds {
		if r == StaleReasonFresh {
			continue
		}
		if got := testutil.ToFloat64(OldestStaleSeconds.WithLabelValues(string(r))); got != 0 {
			t.Fatalf("%s = %v after an empty census, want 0", r, got)
		}
	}
	if n := testutil.CollectAndCount(OldestStaleSeconds); n != len(ReasonKinds)-1 {
		t.Fatalf("%d oldest-stale series, want one per non-fresh reason (%d)", n, len(ReasonKinds)-1)
	}
}

func TestCensusFailsWholeOnAReadError(t *testing.T) {
	now := time.Date(2026, 10, 15, 12, 0, 0, 0, time.UTC)
	boom := errors.New("read failed")
	_, err := Census(context.Background(), Deps{
		Sites: []SiteSchedulingInput{{SiteID: "s", TZ: "UTC"}}, Now: func() time.Time { return now },
		Params: SchedulingParams{RecentClosedDays: 5, BackfillDays: 90},
		StatusFn: func(ctx context.Context, siteID string, days []time.Time, loc *time.Location, now time.Time) ([]DayStatus, error) {
			return nil, boom
		},
	})
	if !errors.Is(err, boom) {
		t.Fatalf("err = %v, want the read error", err)
	}
}

// TestFailureCode: the 14-10 failure was a BuildChunk error wrapping ClickHouse's code 241, several
// layers deep; anything ClickHouse did not raise is "none".
func TestFailureCode(t *testing.T) {
	ex := &chdriver.Exception{Code: 241, Name: "MEMORY_LIMIT_EXCEEDED"}
	wrapped := fmt.Errorf("daystatebuilder: build chunk for s: %w", fmt.Errorf("daystate: setup stage %q: %w", "CREATE TEMPORARY TABLE dstate_marks AS", ex))
	if got := failureCode(wrapped); got != "241" {
		t.Fatalf("code = %q, want 241", got)
	}
	if got := failureCode(errors.New("dial tcp: connection refused")); got != "none" {
		t.Fatalf("code = %q, want none", got)
	}
	before := testutil.ToFloat64(Failures.WithLabelValues(stageBuild, "241"))
	countFailure(stageBuild, wrapped)
	if got := testutil.ToFloat64(Failures.WithLabelValues(stageBuild, "241")) - before; got != 1 {
		t.Fatalf("failures{build,241} moved by %v, want 1", got)
	}
}
