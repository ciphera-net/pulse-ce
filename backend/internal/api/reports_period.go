package api

import (
	"errors"
	"fmt"
	"time"
)

// ─── A report's period, its comparison, and a schedule's calendar ────────────
//
// Every day here is a SITE-LOCAL calendar day. A day is carried as a time.Time at midnight UTC
// (a civil date: only its Y-M-D mean anything) and turned into query instants in the site's zone
// at the edge (reportInstants), so no arithmetic in this file can be shifted by a DST change.
//
// The server owns this: the form sends a preset name, never dates it computed itself.

// Report period presets, the closed set the form offers.
const (
	reportPresetLast30Days  = "last_30_days"
	reportPresetLast90Days  = "last_90_days"
	reportPresetLastMonth   = "last_month"
	reportPresetLastQuarter = "last_quarter"
	reportPresetYearToDate  = "year_to_date"
)

// Compare modes.
const (
	reportComparePrevious = "previous"
	reportCompareYear     = "year"
	reportCompareNone     = "none"
)

// reportMaxDays is the widest period a report covers: a year, like every ranked table
// (database.MaxDateRangeDays).
const reportMaxDays = 366

// reportScheduleHour is the site-local hour on the first day of a period at which a schedule
// runs: after midnight, so the period that ended is complete and flushed.
const reportScheduleHour = 1

// reportPeriodRequest is the form's `period`: a preset, or explicit site-local days.
type reportPeriodRequest struct {
	Preset string `json:"preset"`
	From   string `json:"from"`
	To     string `json:"to"`
}

// civilDay is t's calendar day in loc, as midnight UTC.
func civilDay(t time.Time, loc *time.Location) time.Time {
	l := t.In(loc)
	return time.Date(l.Year(), l.Month(), l.Day(), 0, 0, 0, 0, time.UTC)
}

// dayString formats a civil day as YYYY-MM-DD.
func dayString(d time.Time) string { return d.Format("2006-01-02") }

// parseCivilDay parses YYYY-MM-DD as a civil day.
func parseCivilDay(s string) (time.Time, error) {
	return time.ParseInLocation("2006-01-02", s, time.UTC)
}

// reportInstants turns [from, to] civil days into query instants in loc: the first day's
// midnight to the last day's final microsecond (see ParseDateRange on why a microsecond).
func reportInstants(from, to time.Time, loc *time.Location) (time.Time, time.Time) {
	start := time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, loc)
	end := time.Date(to.Year(), to.Month(), to.Day(), 0, 0, 0, 0, loc).AddDate(0, 0, 1).Add(-time.Microsecond)
	return start, end
}

// monthStart and monthEnd are the first and last civil days of d's month.
func monthStart(d time.Time) time.Time {
	return time.Date(d.Year(), d.Month(), 1, 0, 0, 0, 0, time.UTC)
}
func monthEnd(d time.Time) time.Time {
	return time.Date(d.Year(), d.Month()+1, 0, 0, 0, 0, 0, time.UTC)
}

// quarterStart is the first civil day of d's calendar quarter.
func quarterStart(d time.Time) time.Time {
	m := ((d.Month()-1)/3)*3 + 1
	return time.Date(d.Year(), m, 1, 0, 0, 0, 0, time.UTC)
}

func isWholeMonth(from, to time.Time) bool {
	return from.Day() == 1 && to.Equal(monthEnd(from))
}

func isWholeQuarter(from, to time.Time) bool {
	return from.Equal(quarterStart(from)) && from.Day() == 1 && to.Equal(monthEnd(from.AddDate(0, 2, 0)))
}

// reportDays is the number of civil days [from, to] covers, inclusive.
func reportDays(from, to time.Time) int {
	return int(to.Sub(from).Hours()/24) + 1
}

// resolveReportPeriod turns the form's period into civil days, relative to the site-local today.
// Presets end YESTERDAY: a frozen report holds whole days only ("the last 90 days" on 28 September
// is 30 June to 27 September).
func resolveReportPeriod(p reportPeriodRequest, loc *time.Location, now time.Time) (time.Time, time.Time, error) {
	today := civilDay(now, loc)
	yesterday := today.AddDate(0, 0, -1)
	if p.Preset != "" && (p.From != "" || p.To != "") {
		return time.Time{}, time.Time{}, errors.New("period takes either a preset or from and to, not both")
	}
	switch p.Preset {
	case reportPresetLast30Days:
		return yesterday.AddDate(0, 0, -29), yesterday, nil
	case reportPresetLast90Days:
		return yesterday.AddDate(0, 0, -89), yesterday, nil
	case reportPresetLastMonth:
		first := monthStart(today).AddDate(0, -1, 0)
		return first, monthEnd(first), nil
	case reportPresetLastQuarter:
		first := quarterStart(today).AddDate(0, -3, 0)
		return first, monthEnd(first.AddDate(0, 2, 0)), nil
	case reportPresetYearToDate:
		first := time.Date(today.Year(), 1, 1, 0, 0, 0, 0, time.UTC)
		if yesterday.Before(first) {
			return time.Time{}, time.Time{}, errors.New("the year has only just started: choose another period")
		}
		return first, yesterday, nil
	case "":
	default:
		return time.Time{}, time.Time{}, fmt.Errorf("unknown period preset %q", p.Preset)
	}
	if p.From == "" || p.To == "" {
		return time.Time{}, time.Time{}, errors.New("period needs a preset, or from and to (YYYY-MM-DD)")
	}
	from, err := parseCivilDay(p.From)
	if err != nil {
		return time.Time{}, time.Time{}, errors.New("invalid period.from, use YYYY-MM-DD")
	}
	to, err := parseCivilDay(p.To)
	if err != nil {
		return time.Time{}, time.Time{}, errors.New("invalid period.to, use YYYY-MM-DD")
	}
	if to.Before(from) {
		return time.Time{}, time.Time{}, errors.New("period.from must be on or before period.to")
	}
	if to.After(today) {
		return time.Time{}, time.Time{}, errors.New("a report cannot cover days that have not happened yet")
	}
	if reportDays(from, to) > reportMaxDays {
		return time.Time{}, time.Time{}, fmt.Errorf("a report covers at most %d days", reportMaxDays)
	}
	return from, to, nil
}

// addYearClamped moves a civil day by n years, landing on the month's last day when the day does
// not exist there (29 February).
func addYearClamped(d time.Time, n int) time.Time {
	target := time.Date(d.Year()+n, d.Month(), 1, 0, 0, 0, 0, time.UTC)
	if last := monthEnd(target); d.Day() > last.Day() {
		return last
	}
	return time.Date(d.Year()+n, d.Month(), d.Day(), 0, 0, 0, 0, time.UTC)
}

// reportCompareRange is the period a report compares against, and its label. ok=false for "none".
// "previous" follows the period's shape: a whole month compares with the month before, a whole
// quarter with the quarter before, anything else with the same number of days immediately before.
func reportCompareRange(mode string, from, to time.Time) (time.Time, time.Time, string, bool) {
	switch mode {
	case reportComparePrevious:
		switch {
		case isWholeMonth(from, to):
			first := from.AddDate(0, -1, 0)
			return first, monthEnd(first), "the month before", true
		case isWholeQuarter(from, to):
			first := from.AddDate(0, -3, 0)
			return first, monthEnd(first.AddDate(0, 2, 0)), "the quarter before", true
		}
		n := reportDays(from, to)
		cto := from.AddDate(0, 0, -1)
		label := fmt.Sprintf("the %d days before", n)
		if n == 1 {
			label = "the day before"
		}
		return cto.AddDate(0, 0, -(n - 1)), cto, label, true
	case reportCompareYear:
		if isWholeMonth(from, to) || isWholeQuarter(from, to) {
			first := addYearClamped(from, -1)
			return first, monthEnd(time.Date(to.Year()-1, to.Month(), 1, 0, 0, 0, 0, time.UTC)), "the same period a year earlier", true
		}
		return addYearClamped(from, -1), addYearClamped(to, -1), "the same period a year earlier", true
	}
	return time.Time{}, time.Time{}, "", false
}

// reportPeriodLabel names a period for people: "September 2026" for a whole month, "July to
// September 2026" for a whole quarter, else "30 Jun – 27 Sep 2026" (the year once when both ends
// share it).
func reportPeriodLabel(from, to time.Time) string {
	switch {
	case isWholeMonth(from, to):
		return from.Format("January 2006")
	case isWholeQuarter(from, to):
		return from.Format("January") + " to " + to.Format("January 2006")
	case from.Equal(to):
		return from.Format("2 Jan 2006")
	case from.Year() == to.Year():
		return from.Format("2 Jan") + " – " + to.Format("2 Jan 2006")
	}
	return from.Format("2 Jan 2006") + " – " + to.Format("2 Jan 2006")
}

// Schedule cadences.
const (
	reportEveryMonth   = "month"
	reportEveryQuarter = "quarter"
)

// reportScheduleLastPeriod is the whole month or quarter that ended most recently before now,
// site-local: what a run freezes. Level-triggered on purpose — a run that is late by days still
// freezes the period that just ended, and one that was down for months does not send a backlog.
func reportScheduleLastPeriod(every string, now time.Time, loc *time.Location) (time.Time, time.Time) {
	today := civilDay(now, loc)
	if every == reportEveryQuarter {
		first := quarterStart(today).AddDate(0, -3, 0)
		return first, monthEnd(first.AddDate(0, 2, 0))
	}
	first := monthStart(today).AddDate(0, -1, 0)
	return first, monthEnd(first)
}

// reportScheduleNextRun is the next run strictly after now: reportScheduleHour, site-local, on the
// first day of the next month or quarter.
func reportScheduleNextRun(every string, now time.Time, loc *time.Location) time.Time {
	today := civilDay(now, loc)
	var first time.Time
	if every == reportEveryQuarter {
		first = quarterStart(today).AddDate(0, 3, 0)
	} else {
		first = monthStart(today).AddDate(0, 1, 0)
	}
	// * This month's run may still be ahead today (created at 00:30 on the 1st): it is not
	// * taken — the period it would freeze ended before the schedule existed, and a schedule's
	// * first report is the first period that ends after it was made.
	return time.Date(first.Year(), first.Month(), first.Day(), reportScheduleHour, 0, 0, 0, loc)
}
