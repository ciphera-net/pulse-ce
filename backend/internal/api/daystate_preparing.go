package api

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/analytics/daystatebuilder"
	"github.com/ciphera/pulse-backend/internal/database"
)

// ─── A range per-day state does not cover YET ────────────────────────────────────────────────────
//
// Over DASHBOARD_CH_MAX_RANGE an unfiltered range is answered from per-day state or not at all, and since the ingest
// cut "not at all" is a refusal (422). Measured on a Community Edition server, 10-12-2026: a brand-new site's 12-month
// view was refused three times in a row, and the same request answered 200 about 2.5 minutes later, once the day-state
// builder had built the site's days. Nothing was wrong with that request; it needed time. So a refusal whose only cause
// is per-day state the builder has still to build is answered 503 "try again in a moment" (database.ErrRangePreparing,
// respondAnalyticsReadError), and every other refusal keeps its 422.
//
// The decision is made from the builder's own state and its own rule, never from timing:
//
//   - the read path's per-day verdicts (chdash.DaystateIneligibleError): which requested days ds_meta/ds_dirty could not
//     serve, and why (no state, state older than the data, state built under another timezone or definition). Days
//     before the site's first event or past its retention are already served as empty, so they never appear here;
//   - the builder's schedule (daystatebuilder.Schedule.BuildsAll: the candidate days of its tiers, the same rule its
//     BuildPlan and Census apply) for the site's stored timezone and retention: a day it offers is built by it on its
//     own; a day it never offers (past its backfill horizon, before its retention cutoff) stays refused however long one
//     waits. Every site that is not deleted is scheduled from the builder's next sweep, a new one included, and the open
//     day is offered for a site being viewed, which this request records (DaystateViewMiddleware counts a 5xx).
//
// What never reaches this, and so keeps the 422: a shape per-day state does not store (any filter, a rolling window
// that is not whole site-local days, a filtered range over the raw build's budget), and a day-state read that failed
// for any other reason than ineligibility.

var (
	daystateBuilderScheduleMu sync.RWMutex
	daystateBuilderSchedule   *daystatebuilder.Schedule
	daystateBuilderInProcess  bool // SetDaystateBuilderInProcess
)

// SetDaystateBuilderInProcess records that the day-state builder runs in this process (the Community Edition's
// startDayState), so it builds with this binary's definition (daystate.DefHash) and rebuilds every day state built
// under another one. Cloud's builder is a Deployment of its own, on the image it was last rolled to: between a deploy
// that changes the definition and that roll it never rebuilds those days, so there they keep the 422 rather than a
// "try again in a moment" that would never end.
func SetDaystateBuilderInProcess() {
	daystateBuilderScheduleMu.Lock()
	daystateBuilderInProcess = true
	daystateBuilderScheduleMu.Unlock()
}

func currentDaystateBuilderInProcess() bool {
	daystateBuilderScheduleMu.RLock()
	defer daystateBuilderScheduleMu.RUnlock()
	return daystateBuilderInProcess
}

// SetDaystateBuilderSchedule installs the day-state builder's schedule as this server knows it
// (daystatebuilder.ScheduleFromEnv), once at boot. In the Community Edition the builder runs in this process and reads
// the same settings, so the two cannot differ. Cloud's builder is a Deployment of its own: a setting its ConfigMap sets
// and the server's does not is the code default here, so the server under-promises (it keeps the 422 for a day it
// believes outside the horizon) rather than over-promises, as long as the builder's horizon is not set shorter than
// the server's. Never installed (every test that does not install one), no refusal is ever answered "preparing".
func SetDaystateBuilderSchedule(s daystatebuilder.Schedule) {
	daystateBuilderScheduleMu.Lock()
	daystateBuilderSchedule = &s
	daystateBuilderScheduleMu.Unlock()
}

func currentDaystateBuilderSchedule() (daystatebuilder.Schedule, bool) {
	daystateBuilderScheduleMu.RLock()
	defer daystateBuilderScheduleMu.RUnlock()
	if daystateBuilderSchedule == nil {
		return daystatebuilder.Schedule{}, false
	}
	return *daystateBuilderSchedule, true
}

// daystateRangePreparing reports whether a range per-day state could not answer (err, from a chdash day-state read)
// will be answered once the day-state builder has built it: err names the days state could not serve
// (chdash.DaystateIneligibleError), and every one of them is
//
//   - judged in the timezone the builder builds the site's days in: in.Timezone is the stored zone, not the UTC the
//     read falls back to for a zone it cannot use (state built in the stored zone would never match that read);
//   - a day state is read for at all: never the open day on a server that does not read it from state
//     (chdash.VerdictOpenDayBuild, DAYSTATE_OPEN_DAY off);
//   - built under this server's definition, or by a builder that runs in this process (builderInProcess) and so
//     rebuilds a day built under another one (chdash.VerdictDefHashMismatch, SetDaystateBuilderInProcess);
//   - offered by the builder's schedule for the site at now (sched.BuildsAll).
//
// Anything else is false: an error that names no day (no ingest watermark to judge against, no requested day, a
// failure that is not an ineligibility), or one day outside the schedule.
func daystateRangePreparing(err error, in database.TodaySinglePassInput, sched daystatebuilder.Schedule, builderInProcess bool, now time.Time) bool {
	var ie *chdash.DaystateIneligibleError
	if !errors.As(err, &ie) || ie.NoWatermark || len(ie.Days) == 0 {
		return false
	}
	if in.SiteTimezone == "" || in.Timezone != in.SiteTimezone {
		return false
	}
	days := make([]time.Time, 0, len(ie.Days))
	for _, v := range ie.Days {
		if v.Reason == chdash.VerdictOpenDayBuild {
			return false
		}
		if v.Reason == chdash.VerdictDefHashMismatch && !builderInProcess {
			return false
		}
		days = append(days, v.Day)
	}
	return sched.BuildsAll(in.SiteTimezone, in.RetentionMonths, now, days)
}

// daystateUnservedError is the error a read fails with when per-day state could not answer it and no other engine may:
// errSharedBuildOverRange, which the read router and the dashboard count as daystate_ineligible and refuse after the
// ingest cut. It also carries database.ErrRangePreparing when the builder has still to build every day state could
// not serve (daystateRangePreparing), so that refusal is answered "try again in a moment". dsErr is the day-state
// read's own error, nil when it was never tried (the request's shape is not one state answers).
func daystateUnservedError(dsErr error, in database.TodaySinglePassInput) error {
	if sched, ok := currentDaystateBuilderSchedule(); ok &&
		daystateRangePreparing(dsErr, in, sched, currentDaystateBuilderInProcess(), time.Now()) {
		return fmt.Errorf("%w (%w)", errSharedBuildOverRange, database.ErrRangePreparing)
	}
	return errSharedBuildOverRange
}
