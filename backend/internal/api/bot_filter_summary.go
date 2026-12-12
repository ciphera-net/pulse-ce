package api

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/botfilter"
)

// GET /sites/:id/bot-filter: the Settings page's "Kept out of your stats" (Cerberus v2, design
// an internal note §5). What the bot filter left out of one site's numbers, by rule,
// over the last 24 hours, 7 days and 90 days, in two units that are never added together:
//
//   - page views turned away as they arrived: never stored, so they belong to no visit (site_ingest_drops, kept
//     90 days, which is why there is no "all time");
//   - visits filtered once they were over: held (pulse.conviction_holds), by the visit's first event.
//
// A rule that never judges at a moment answers null there, never 0 (botfilter.Rule.AtArrival, AfterVisit). After the
// rules come the visits an operator held by hand ("manual", botfilter.ManualVerdictID), then the previous filter's
// work, "earlier": the page views it still keeps out and the visits it holds, until they age out of the windows.
//
// The rule names are the bot filter's own: they are stored with every filtered visit and published, so they are a
// contract (internal/botfilter/rule.go). Nothing else of the drop taxonomy reaches a site owner here.
//
// The totals and the rows by rule are every team's: once the bot filter judges ingest, nothing else can count what it
// turned away.

// BotFilterSummaryCounts is the Postgres half (database.Client).
type BotFilterSummaryCounts interface {
	BotFilterTurnedAway(ctx context.Context, siteID string, starts []time.Time, to time.Time) (map[string][]int64, error)
	BotFilterEarlierPageviews(ctx context.Context, siteID string, starts []time.Time, to time.Time) ([]int64, error)
}

// BotFilterSummaryHolds is the ClickHouse half (chdash.Client).
type BotFilterSummaryHolds interface {
	BotFilterHeld(ctx context.Context, siteID string, ruleVerdicts []string, starts []time.Time, to time.Time) (map[string][]int64, error)
}

// BotFilterSummaryRule is one row: a rule, or "earlier" for the previous filter.
type BotFilterSummaryRule struct {
	Rule      string `json:"rule"`
	PageViews *int64 `json:"page_views"`
	Visits    *int64 `json:"visits"`
}

// BotFilterSummaryWindow is one window, [from, to).
type BotFilterSummaryWindow struct {
	Window    string    `json:"window"`
	From      time.Time `json:"from"`
	To        time.Time `json:"to"`
	PageViews int64     `json:"page_views"`
	Visits    int64     `json:"visits"`
	// Rules is the window's rows: each rule, then the manual holds, then the previous filter's.
	Rules []BotFilterSummaryRule `json:"rules"`
}

// BotFilterSummary is the answer.
type BotFilterSummary struct {
	FilterBots bool                     `json:"filter_bots"`
	Windows    []BotFilterSummaryWindow `json:"windows"`
}

// botFilterEarlier is the previous filter's row, botFilterManual the operator's manual holds' row.
const (
	botFilterEarlier = "earlier"
	botFilterManual  = "manual"
)

var botFilterSummaryWindows = []struct {
	key string
	d   time.Duration
}{{"24h", 24 * time.Hour}, {"7d", 7 * 24 * time.Hour}, {"90d", 90 * 24 * time.Hour}}

// botFilterSummaryEnd is the windows' end: the end of the current UTC hour, so every window starts on the hour, as
// the page-view counter's buckets do, and covers the hour in progress.
func botFilterSummaryEnd(now time.Time) time.Time {
	return now.UTC().Truncate(time.Hour).Add(time.Hour)
}

// BotFilterSummaryHandler answers GET /sites/:id/bot-filter for a member of the site's team. holds is nil when
// ClickHouse is not configured; the answer is then 503, never a page with the visits left out.
func BotFilterSummaryHandler(sites SiteAccessStore, counts BotFilterSummaryCounts, holds BotFilterSummaryHolds, now func() time.Time) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		site := verifySiteOwnership(c, sites, siteID)
		if site == nil {
			return
		}
		if holds == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "The bot filter's counts are not available right now"})
			return
		}
		summary, err := botFilterSummary(c.Request.Context(), siteID, counts, holds, now())
		if err != nil {
			slog.Error("failed to read the bot filter's counts", "error", err, "siteID", siteID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to load what the bot filter kept out"})
			return
		}
		summary.FilterBots = site.FilterBots
		c.JSON(http.StatusOK, summary)
	}
}

func botFilterSummary(ctx context.Context, siteID string, counts BotFilterSummaryCounts, holds BotFilterSummaryHolds, now time.Time) (*BotFilterSummary, error) {
	to := botFilterSummaryEnd(now)
	starts := make([]time.Time, len(botFilterSummaryWindows))
	for i, w := range botFilterSummaryWindows {
		starts[i] = to.Add(-w.d)
	}
	verdicts := make([]string, 0, len(botfilter.Rules)+1)
	for _, r := range botfilter.Rules {
		verdicts = append(verdicts, r.VerdictID())
	}
	verdicts = append(verdicts, botfilter.ManualVerdictID())

	turnedAway, err := counts.BotFilterTurnedAway(ctx, siteID, starts, to)
	if err != nil {
		return nil, err
	}
	earlierPageviews, err := counts.BotFilterEarlierPageviews(ctx, siteID, starts, to)
	if err != nil {
		return nil, err
	}
	held, err := holds.BotFilterHeld(ctx, siteID, verdicts, starts, to)
	if err != nil {
		return nil, err
	}

	at := func(m map[string][]int64, key string, i int) int64 {
		if v, ok := m[key]; ok && i < len(v) {
			return v[i]
		}
		return 0
	}
	out := &BotFilterSummary{}
	for i, w := range botFilterSummaryWindows {
		win := BotFilterSummaryWindow{Window: w.key, From: starts[i], To: to}
		for _, r := range botfilter.Rules {
			row := BotFilterSummaryRule{Rule: string(r)}
			if r.AtArrival() {
				n := at(turnedAway, "bot_"+string(r), i)
				row.PageViews = &n
				win.PageViews += n
			}
			if r.AfterVisit() {
				n := at(held, r.VerdictID(), i)
				row.Visits = &n
				win.Visits += n
			}
			win.Rules = append(win.Rules, row)
		}
		manualVisits := at(held, botfilter.ManualVerdictID(), i)
		win.Rules = append(win.Rules, BotFilterSummaryRule{Rule: botFilterManual, Visits: &manualVisits})
		win.Visits += manualVisits
		earlierPV := int64(0)
		if i < len(earlierPageviews) {
			earlierPV = earlierPageviews[i]
		}
		earlierVisits := at(held, "", i)
		win.Rules = append(win.Rules, BotFilterSummaryRule{Rule: botFilterEarlier, PageViews: &earlierPV, Visits: &earlierVisits})
		win.PageViews += earlierPV
		win.Visits += earlierVisits
		out.Windows = append(out.Windows, win)
	}
	// A bot_ reason this binary has no rule for is a newer deploy's rule: left out, and said so.
	for reason := range turnedAway {
		if r := botfilter.Rule(strings.TrimPrefix(reason, "bot_")); !r.Valid() || !r.AtArrival() {
			slog.Warn("bot filter counts: a drop reason this binary has no request rule for", "reason", reason, "siteID", siteID)
		}
	}
	return out, nil
}
