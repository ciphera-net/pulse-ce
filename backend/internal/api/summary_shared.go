package api

import (
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// Two helpers the free summaries share with paid pages, split out on 07-12-2026 (Community Edition plan, D12):
// uptimeShare, which the monthly summary's uptime line reads as the Uptime page does, and watchFirstDay, which the
// site moments read as Analyst's watcher does.

// * uptimeShare is the availability of a set of daily rollups, in percent: the checks that found the site up over
// * the checks that found it up or down. A check that learned nothing about the site (inconclusive: a bot check, a
// * refusal, a redirect elsewhere) is on neither side, and neither is a 'degraded' one of before 23-11-2026. With
// * nothing counted the figure is 100, as it always was for a range without checks; the page reads the counts and
// * says "no data" itself.
func uptimeShare(stats []*database.UptimeDailyStat) float64 {
	var up, down int
	for _, s := range stats {
		up += s.SuccessfulChecks
		down += s.FailedChecks
	}
	if up+down == 0 {
		return 100.0
	}
	return float64(up) / float64(up+down) * 100
}

// watchFirstDay is the first day, from `from` on, that the site's own tracking covers: not before the site was
// created (its creation day in its zone), and after any import's span (those days are the import's, even where the
// site was already tracking).
func watchFirstDay(created time.Time, tz string, span *database.ImportedSpan, from string) string {
	loc, err := time.LoadLocation(tz)
	if err != nil {
		loc = time.UTC
	}
	first := from
	if c := created.In(loc).Format("2006-01-02"); c > first {
		first = c
	}
	if span != nil && span.Through >= first {
		if t, err := time.Parse("2006-01-02", span.Through); err == nil {
			first = t.AddDate(0, 0, 1).Format("2006-01-02")
		}
	}
	return first
}
