package daystatebuilder

import "time"

// Schedule is the part of the builder's configuration that decides WHICH (site, day)s it builds: whether it keeps the
// open day, and how far back its tiers reach (scheduler.go). The API server holds the same values (ScheduleFromEnv:
// the same variables, read with the same defaults as Load and ForServer) so that a dashboard read per-day state could
// not answer can be told apart: days the builder has still to build (a new site, days not built yet) are answered
// "try again in a moment", days it never builds keep the refusal (internal/api daystateRangePreparing).
type Schedule struct {
	OpenDayEnabled   bool
	RecentClosedDays int
	BackfillDays     int
}

// Schedule is cfg's scheduling half.
func (cfg *Config) Schedule() Schedule {
	return Schedule{OpenDayEnabled: cfg.OpenDayEnabled, RecentClosedDays: cfg.RecentClosedDays, BackfillDays: cfg.BackfillDays}
}

// ScheduleFromEnv reads DAYSTATE_OPEN_DAY, DAYSTATE_RECENT_CLOSED_DAYS and DAYSTATE_BACKFILL_DAYS exactly as Load and
// ForServer read them (withSettings calls it), defaults per edition included. In the Community Edition the builder
// runs inside the server, so the server's values are the builder's. Cloud's builder is a Deployment of its own with
// its own ConfigMap: there the server reads its own environment, so a setting the server is not given is the code
// default, never the builder's value.
func ScheduleFromEnv() (Schedule, error) {
	var s Schedule
	var err error
	if s.OpenDayEnabled, err = parseOpenDayFlag(getEnv("DAYSTATE_OPEN_DAY", byEdition("", "on"))); err != nil {
		return Schedule{}, err
	}
	if s.RecentClosedDays, err = parseNonNegativeInt("DAYSTATE_RECENT_CLOSED_DAYS", 5); err != nil {
		return Schedule{}, err
	}
	if s.BackfillDays, err = parseNonNegativeInt("DAYSTATE_BACKFILL_DAYS", byEdition(90, 400)); err != nil {
		return Schedule{}, err
	}
	return s, nil
}

// BuildsAll reports whether the builder's scheduler offers every one of days for a site stored with timezone tz and
// data_retention_months retentionMonths, at now: each day (a site-local midnight in tz) is a candidate of one of its
// tiers, under the same rule BuildPlan and Census apply (siteCandidateDays). The site is taken as recently viewed, so
// the open day counts whenever the builder keeps open days at all: the caller is answering a read of the site, which
// DaystateViewMiddleware records as a view. A timezone the builder cannot load is a site it skips, so nothing is
// offered for it. An empty days is false: there is nothing the builder is building.
func (s Schedule) BuildsAll(tz string, retentionMonths int, now time.Time, days []time.Time) bool {
	if len(days) == 0 {
		return false
	}
	site := SiteSchedulingInput{TZ: tz, RecentlyViewed: true, RetentionMonths: retentionMonths}
	deps := Deps{OpenDayEnabled: s.OpenDayEnabled, Params: SchedulingParams{RecentClosedDays: s.RecentClosedDays, BackfillDays: s.BackfillDays}}
	var loc *time.Location
	offered := map[string]bool{}
	for _, tier := range Tiers {
		l, ds, ok := siteCandidateDays(tier, site, now, deps)
		if !ok {
			continue
		}
		loc = l
		for _, d := range ds {
			offered[d.Format("2006-01-02")] = true
		}
	}
	if loc == nil {
		return false
	}
	for _, d := range days {
		if !offered[d.In(loc).Format("2006-01-02")] {
			return false
		}
	}
	return true
}
