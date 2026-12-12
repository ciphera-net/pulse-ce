//go:build !community

package api

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/database"
)

// The events history of one team (28-11-2026, Warden's team page): its billed events per calendar month, the last
// usageHistoryMonths months including the current one.
//
// Calendar months in UTC, because that is the billing window of every team that does not pay from a payment date
// (billing.UsageWindow: the free plan, a grant, no billing row), so the current month here is the usage meter's own
// count of it. A team paying from a payment date has a window starting on that date; its history is still calendar
// months, and the response says so (`basis`).
//
// The count is the meter's: database.OrgEventsByMonthClickHouseSQL shares its clauses, over the site roster the meter
// reads (ListAllSiteIDsByOrganizationID, a soft-deleted site inside its grace window included). A site deleted for good
// takes its events with it, so a past month reads what Pulse holds NOW, which can be less than it counted then.
//
// Loaded only when an operator asks for it: one ClickHouse GROUP BY over at most 12 monthly partitions (measured
// 27-11-2026: pulse.events held 1.65 M rows in all, and the meter's counts took p95 23 ms).

// usageHistoryMonths is how many calendar months the history covers, the current one included.
const usageHistoryMonths = 12

// usageHistoryBasis names what a month is, so a reader never mistakes it for a billing window.
const usageHistoryBasis = "utc_calendar_month"

type usageHistoryMonth struct {
	// Month is the calendar month, "2026-11".
	Month string `json:"month"`
	// Start and End are the month's first instant and the next month's, UTC.
	Start string `json:"start"`
	End   string `json:"end"`
	// Events is the billed events counted in the month. A month with none is 0: the count was taken.
	Events int64 `json:"events"`
	// Partial marks the current month, counted so far.
	Partial bool `json:"partial"`
}

type usageHistoryResponse struct {
	// Months runs oldest first, from the team's first month (or the start of the range) to the current one.
	Months    []usageHistoryMonth `json:"months"`
	Basis     string              `json:"basis"`
	CountedAt string              `json:"counted_at"`
}

// startOfMonthUTC is the first instant of t's calendar month in UTC.
func startOfMonthUTC(t time.Time) time.Time {
	u := t.UTC()
	return time.Date(u.Year(), u.Month(), 1, 0, 0, 0, 0, time.UTC)
}

// usageHistoryRange is the history's half-open range: the first instant of the month usageHistoryMonths-1 months
// before now's, to the first instant of the month after now's.
func usageHistoryRange(now time.Time) (start, end time.Time) {
	current := startOfMonthUTC(now)
	return current.AddDate(0, -(usageHistoryMonths - 1), 0), current.AddDate(0, 1, 0)
}

// usageHistoryFill turns the counted months into the history: every month of the range, zero where nothing was
// counted, oldest first. Months before the team existed are left out when they hold nothing (a team created in
// August has no history in March); a month that holds events is never left out, whatever the creation date says,
// because a count is a fact and a creation date can be later than a site's first events (a site moved in from
// another team). created nil keeps the whole range.
func usageHistoryFill(now time.Time, created *time.Time, counts []database.OrgMonthEvents) []usageHistoryMonth {
	start, end := usageHistoryRange(now)
	current := startOfMonthUTC(now)
	byMonth := make(map[time.Time]int64, len(counts))
	for _, c := range counts {
		// The month from the value's own fields: a first-of-month decoded in another location is still that month.
		byMonth[time.Date(c.Month.Year(), c.Month.Month(), 1, 0, 0, 0, 0, time.UTC)] += c.Events
	}
	var createdMonth time.Time
	if created != nil && !created.IsZero() {
		createdMonth = startOfMonthUTC(*created)
	}
	out := make([]usageHistoryMonth, 0, usageHistoryMonths)
	for m := start; m.Before(end); m = m.AddDate(0, 1, 0) {
		n := byMonth[m]
		if len(out) == 0 && n == 0 && !createdMonth.IsZero() && m.Before(createdMonth) {
			continue
		}
		next := m.AddDate(0, 1, 0)
		out = append(out, usageHistoryMonth{
			Month:   m.Format("2006-01"),
			Start:   m.Format(time.RFC3339),
			End:     next.Format(time.RFC3339),
			Events:  n,
			Partial: m.Equal(current),
		})
	}
	return out
}

// AdminOrgUsageHistoryHandler serves GET /internal/admin/orgs/:id/usage/history: the team's billed events per calendar
// month (usageHistoryFill). A count that could not be read is a 503 with the reason, never a history of zeros.
func AdminOrgUsageHistoryHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		orgID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		ctx := c.Request.Context()
		now := time.Now().UTC()

		directory, err := db.GetOrganizationsByIDs(ctx, []string{orgID})
		if err != nil {
			slog.Error("admin usage history: team directory read failed", "component", "admin", "orgID", orgID, "error", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to read the team"})
			return
		}
		var created *time.Time
		if info, ok := directory[orgID]; ok {
			created = &info.CreatedAt
		}

		siteIDs, err := db.ListAllSiteIDsByOrganizationID(ctx, orgID)
		if err != nil {
			slog.Error("admin usage history: site list failed", "component", "admin", "orgID", orgID, "error", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to list the team's sites"})
			return
		}

		var counts []database.OrgMonthEvents
		if len(siteIDs) > 0 {
			client, timeout, watermarkBudget := getBillingUsageCHConfig()
			if client == nil {
				c.JSON(http.StatusServiceUnavailable, gin.H{"error": "The events history cannot be read: ClickHouse is not configured here."})
				return
			}
			if timeout <= 0 || timeout > adminUsageTimeout {
				timeout = adminUsageTimeout
			}
			hctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			start, end := usageHistoryRange(now)
			counts, err = client.GetOrgEventsByMonthCH(hctx, siteIDs, start, end, database.ReadSnapshotAt(hctx).UTC(), watermarkBudget)
			if err != nil {
				slog.Warn("admin usage history: count failed", "component", "admin", "orgID", orgID, "error", err)
				c.JSON(http.StatusServiceUnavailable, gin.H{"error": "Pulse could not count this team's events. Try again in a minute."})
				return
			}
		}

		c.JSON(http.StatusOK, usageHistoryResponse{
			Months:    usageHistoryFill(now, created, counts),
			Basis:     usageHistoryBasis,
			CountedAt: now.Format(time.RFC3339),
		})
	}
}
