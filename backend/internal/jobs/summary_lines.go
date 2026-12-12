package jobs

import (
	"context"
	"log/slog"
	"slices"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// The summaries' lines (copy round 24, C24-4 A, ruled 29-11-2026; the Google line's days copy round 25, C25-1 A): under
// each site of the weekly summary, Google search over Google's last seven days, the visits kept out of the week's
// numbers as automated and the funnel with the most entries; under each site of the monthly summary, its uptime and the
// page that took off. Only for a workspace in the summary-lines beta (features.SummaryLines); a workspace outside it
// gets the summary exactly as before.
//
// 🔑 A LINE NEVER HOLDS BACK ITS SUMMARY. Each line is read on its own: a line with nothing true to say is absent, and
// a line whose read failed is absent too, logged and counted (pulse_summary_lines_total{outcome="error"}), while the
// summary and its other lines go out. The numbers above the lines decide whether the email is sent; the lines only
// add to it, as Analyst's section does (addAnalystChanges).

// SummaryLinesReader reads a site's lines (api.SummaryLines satisfies it). Each line is read on its own: Failed names
// the lines whose read failed (left nil or 0), and the error, when not nil, joins their errors for the log.
type SummaryLinesReader interface {
	WeeklySiteLines(ctx context.Context, site *database.Site, week time.Time) (WeeklySiteLines, error)
	MonthlySiteLines(ctx context.Context, site *database.Site, month time.Time) (MonthlySiteLines, error)
}

// Line names, as Failed and the metric carry them.
const (
	SummaryLineSearch  = "search"
	SummaryLineKeptOut = "kept_out"
	SummaryLineFunnel  = "funnel"
	SummaryLineUptime  = "uptime"
	SummaryLineTookOff = "took_off"
)

// WeeklySiteLines is one site's weekly lines: nil (or 0 for the count) when the line has nothing true to say.
type WeeklySiteLines struct {
	Search           *notifications.SummarySearch
	AutomatedKeptOut int64
	Funnel           *notifications.SummaryFunnel
	Failed           []string
}

// MonthlySiteLines is one site's monthly lines: nil when the line has nothing true to say.
type MonthlySiteLines struct {
	Uptime  *notifications.SummaryUptime
	TookOff *notifications.SummaryTookOff
	Failed  []string
}

// linesOn reports whether a workspace's summaries carry the lines: a reader is set and the beta is on for it.
func linesOn(reader SummaryLinesReader, flags features.Flags, orgID string) bool {
	return reader != nil && flags.Enabled(features.SummaryLines, features.Subject{OrganizationID: orgID})
}

// countLine records one line's outcome for one site.
func countLine(summary, line string, failed []string, stated bool) {
	switch {
	case slices.Contains(failed, line):
		metrics.SummaryLines.WithLabelValues(summary, line, "error").Inc()
	case stated:
		metrics.SummaryLines.WithLabelValues(summary, line, "stated").Inc()
	default:
		metrics.SummaryLines.WithLabelValues(summary, line, "none").Inc()
	}
}

// sitesByID indexes a workspace's sites, so a payload's site row finds the site it was read from.
func sitesByID(sites []*database.Site) map[string]*database.Site {
	out := make(map[string]*database.Site, len(sites))
	for _, s := range sites {
		out[s.ID] = s
	}
	return out
}

// addWeeklyLines puts each listed site's lines into a weekly payload, for a workspace in the beta.
func addWeeklyLines(ctx context.Context, reader SummaryLinesReader, flags features.Flags, p *notifications.SummaryWeeklyPayload, orgID string, sites []*database.Site, week time.Time) {
	if p == nil || !linesOn(reader, flags, orgID) {
		return
	}
	byID := sitesByID(sites)
	for i := range p.Sites {
		site := byID[p.Sites[i].SiteID]
		if site == nil {
			continue
		}
		lines, err := reader.WeeklySiteLines(ctx, site, week)
		if err != nil {
			slog.Error("weekly summary: a line could not be read; the summary goes out without it",
				"orgID", orgID, "siteID", site.ID, "week", week.Format("2006-01-02"), "lines", lines.Failed, "error", err)
		}
		p.Sites[i].Search, p.Sites[i].AutomatedKeptOut, p.Sites[i].Funnel = lines.Search, lines.AutomatedKeptOut, lines.Funnel
		countLine("weekly", SummaryLineSearch, lines.Failed, lines.Search != nil)
		countLine("weekly", SummaryLineKeptOut, lines.Failed, lines.AutomatedKeptOut > 0)
		countLine("weekly", SummaryLineFunnel, lines.Failed, lines.Funnel != nil)
	}
}

// addMonthlyLines puts each listed site's lines into a monthly payload, for a workspace in the beta.
func addMonthlyLines(ctx context.Context, reader SummaryLinesReader, flags features.Flags, p *notifications.SummaryMonthlyPayload, orgID string, sites []*database.Site, month time.Time) {
	if p == nil || !linesOn(reader, flags, orgID) {
		return
	}
	byID := sitesByID(sites)
	for i := range p.Sites {
		site := byID[p.Sites[i].SiteID]
		if site == nil {
			continue
		}
		lines, err := reader.MonthlySiteLines(ctx, site, month)
		if err != nil {
			slog.Error("monthly summary: a line could not be read; the summary goes out without it",
				"orgID", orgID, "siteID", site.ID, "month", month.Format("2006-01"), "lines", lines.Failed, "error", err)
		}
		p.Sites[i].Uptime, p.Sites[i].TookOff = lines.Uptime, lines.TookOff
		countLine("monthly", SummaryLineUptime, lines.Failed, lines.Uptime != nil)
		countLine("monthly", SummaryLineTookOff, lines.Failed, lines.TookOff != nil)
	}
}
