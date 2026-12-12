package daystatebuilder

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
)

// Why a census, and not the sweep's own plan (14-10-2026): the staleness gauges used to be set from
// each sweep's plan, and a plan is ONE site in one tier (BuildPlan stops at the first stale site). A
// recently viewed site's open day comes first and is rebuilt every OpenDayDebounce, so the gauges
// followed whichever site the sweep had just picked: ~35 s for an open day, 0 when nothing was
// planned, the stuck day's age only on the sweeps that reached it. On 14-10 a chunk of the busiest
// site failed ~150 times an hour from 09:00 to 20:21 UTC, the gauge alternated between ~35 s and
// ~48 h, and PulseDaystateOldestStaleTooOld (for: 5m) was pending 214 minutes without ever firing.
// The census reads every site and every tier, so a stuck day stays in the gauge whatever the sweeps
// are doing, and it runs on its own goroutine, so a build that hangs cannot freeze it either.

// StaleDay is one (site, day) a census found not fresh: stale, or stale and waiting out a debounce.
type StaleDay struct {
	SiteID string
	Day    time.Time
	Loc    *time.Location
	Tier   PriorityTier
	Reason StaleReason
	// Built is false for a day with no build at all (StaleReasonNoMeta); LastBuiltAt is its previous
	// build's ds_meta.built_at otherwise.
	Built       bool
	LastBuiltAt time.Time
}

// Census classifies every candidate day of every site, in every tier, exactly as BuildPlan would
// (siteCandidateDays + classifyDay), without stopping at the first stale site and without estimating
// or building anything. It reads one StatusFn per site (every tier's days together), the work an idle
// sweep already does every TickInterval.
func Census(ctx context.Context, deps Deps) ([]StaleDay, error) {
	now := deps.Now()
	var out []StaleDay
	for _, site := range deps.Sites {
		var loc *time.Location
		var days []time.Time
		tierOf := map[string]PriorityTier{}
		for _, tier := range Tiers {
			l, ds, ok := siteCandidateDays(tier, site, now, deps)
			if !ok {
				continue
			}
			loc = l
			for _, d := range ds {
				tierOf[d.Format("2006-01-02")] = tier
				days = append(days, d)
			}
		}
		if len(days) == 0 {
			continue
		}
		statuses, err := deps.StatusFn(ctx, site.SiteID, days, loc, now)
		if err != nil {
			return nil, fmt.Errorf("daystatebuilder: census: fetch day statuses for %s: %w", site.SiteID, err)
		}
		for _, st := range statuses {
			tier := tierOf[st.Day.Format("2006-01-02")]
			if _, reason := classifyDay(st, tier, site, loc, deps.OpenDayEnabled, now); reason != StaleReasonFresh {
				built := st.Meta.Exists && !st.Meta.BuiltAt.IsZero()
				out = append(out, StaleDay{
					SiteID: site.SiteID, Day: st.Day, Loc: loc, Tier: tier, Reason: reason,
					Built: built, LastBuiltAt: st.Meta.BuiltAt,
				})
			}
		}
	}
	return out, nil
}

// CensusSummary is what one census publishes.
type CensusSummary struct {
	StaleDays int
	// Oldest is, per reason, the longest any day of that reason has stayed stale (0 when none).
	Oldest map[StaleReason]time.Duration
	// OldestDay/OldestAge name the single oldest stale day, for the log line.
	OldestDay StaleDay
	OldestAge time.Duration
}

// staleTracker measures how long each day has STAYED stale. staleAge alone measures from the previous
// build, which is not the same thing for a settled day: a day built two days ago that becomes stale
// now (a late event, a seal, a deploy that changed the definition) would read as two days stale the
// moment it is marked, and a definition change would read every day of the fleet that way during the
// 20-40 minute rebuild that follows it. So a day's stale time is also capped by how long this process
// has seen it stale: the first census that found it starts the clock, and a census that finds it
// fresh again ends the episode. A restart starts every clock again, so a day stuck across a restart
// reads its stale time since the restart: the alert holds its last reading for 10 minutes and fires
// again 20 minutes after the restart if the day is still stuck.
type staleTracker struct {
	firstSeen map[string]time.Time
}

func newStaleTracker() *staleTracker { return &staleTracker{firstSeen: map[string]time.Time{}} }

func staleKey(d StaleDay) string { return d.SiteID + "|" + d.Day.Format("2006-01-02") }

// observe folds one complete census into the tracker and summarises it. A failed census must not be
// observed (its days would end every episode it did not reach).
func (t *staleTracker) observe(days []StaleDay, now time.Time) CensusSummary {
	sum := CensusSummary{StaleDays: len(days), Oldest: map[StaleReason]time.Duration{}}
	seen := make(map[string]time.Time, len(days))
	for _, d := range days {
		k := staleKey(d)
		first, ok := t.firstSeen[k]
		if !ok {
			first = now
		}
		seen[k] = first
		age := staleAge(d.LastBuiltAt, d.Built, d.Day, d.Loc, now)
		if since := now.Sub(first); since < age {
			age = since
		}
		if age > sum.Oldest[d.Reason] {
			sum.Oldest[d.Reason] = age
		}
		if age > sum.OldestAge || sum.OldestDay.SiteID == "" {
			sum.OldestAge, sum.OldestDay = age, d
		}
	}
	t.firstSeen = seen
	return sum
}

// publish sets the staleness gauges from one census: every non-fresh reason gets a value, 0 when no
// day has it, so a reason whose last day was built drops to 0 instead of keeping its old age.
func (s CensusSummary) publish() {
	StaleDays.Set(float64(s.StaleDays))
	for _, r := range ReasonKinds {
		if r == StaleReasonFresh {
			continue
		}
		OldestStaleSeconds.WithLabelValues(string(r)).Set(s.Oldest[r].Seconds())
	}
}

// censusTimeout bounds one census, so a hung read is counted as a failure instead of freezing the
// gauges at their last value.
const censusTimeout = 2 * time.Minute

// censusLoop runs a census every Cfg.CensusInterval until ctx is done, on its own goroutine.
func (l *Loop) censusLoop(ctx context.Context) {
	tracker := newStaleTracker()
	for {
		l.censusOnce(ctx, tracker)
		select {
		case <-ctx.Done():
			return
		case <-time.After(l.Cfg.CensusInterval):
		}
	}
}

func (l *Loop) censusOnce(ctx context.Context, tracker *staleTracker) {
	cctx, cancel := context.WithTimeout(ctx, censusTimeout)
	defer cancel()
	sites, err := LoadSiteSchedulingInputs(cctx, l.pg(), l.now(), l.Cfg.OpenDayEnabled, l.Cfg.OpenDayWindow)
	if err == nil {
		var days []StaleDay
		days, err = Census(cctx, l.deps(sites))
		if err == nil {
			sum := tracker.observe(days, l.now())
			sum.publish()
			l.census.Store(&sum)
			if sum.OldestAge >= 5*time.Minute {
				slog.Info("daystate: census", "stale_days", sum.StaleDays, "oldest_site_id", sum.OldestDay.SiteID,
					"oldest_day", sum.OldestDay.Day.Format("2006-01-02"), "oldest_reason", string(sum.OldestDay.Reason),
					"oldest_tier", sum.OldestDay.Tier.String(), "oldest_age", sum.OldestAge.Round(time.Second).String())
			}
			return
		}
	}
	if ctx.Err() != nil {
		return
	}
	countFailure("census", err)
	slog.Error("daystate: census failed", "error", err)
}

// Failure stages: where a sweep or census failed (pulse_daystate_failures_total{stage}).
const (
	stageSites  = "sites"
	stagePlan   = "plan"
	stageBuild  = "build"
	stageCensus = "census"
)

var failureStages = []string{stageSites, stagePlan, stageBuild, stageCensus}

// failureCode is the ClickHouse exception code an error carries (241 is the memory limit the 14-10
// chunk hit, 159 a timeout), or "none" for an error ClickHouse did not raise: a connection, Postgres
// or context failure.
func failureCode(err error) string {
	var ex *chdriver.Exception
	if errors.As(err, &ex) {
		return strconv.Itoa(int(ex.Code))
	}
	return "none"
}

func countFailure(stage string, err error) {
	Failures.WithLabelValues(stage, failureCode(err)).Inc()
}
