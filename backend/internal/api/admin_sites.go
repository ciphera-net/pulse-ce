//go:build !community

package api

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/sitefleet"
)

// AdminSitesHandler answers GET /internal/admin/sites: every live site as the operator sees it on Warden's Sites page
// (30-11-2026), for "where is this site, and is it reporting". Per site: its team, its install state (the rule the team
// page's dot shows, database.InstallStatusAt), its last event, its uptime monitors and their state, its newest
// successful performance check per strategy, and its billed events this UTC month (the usage meter's clauses, read
// from ClickHouse). Every state is computed by package sitefleet, so Warden only lays it out. Warden is the only caller.
//
// Read-only, and operator-only like everything under /internal/admin: site ids and domains, team ids and names,
// statuses, scores, counts and times, never an address. Nothing is recorded, as for the team list. A Postgres read that
// fails is a 500 with a sentence; a ClickHouse count that fails leaves the view standing with every site's events null
// and the reason in `events.error`.
func AdminSitesHandler(src sitefleet.Source) gin.HandlerFunc {
	return func(c *gin.Context) {
		o, err := sitefleet.BuildOverview(c.Request.Context(), src, siteEventCounter(), time.Now())
		if err != nil {
			slog.Error("sites overview: could not read the sites", "component", "admin", "error", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "the sites overview could not be read"})
			return
		}
		c.JSON(http.StatusOK, o)
	}
}

// siteEventCounter is the Sites page's events column: the ClickHouse client and budgets the usage meter itself counts
// with (SetBillingUsageCHConfig), so a site's figure is counted as the meter counts it. Nil where no client is
// configured (staging, local development): the page then says the month is not counted here, never 0.
func siteEventCounter() sitefleet.EventCounter {
	client, timeout, watermarkBudget := getBillingUsageCHConfig()
	if client == nil {
		return nil
	}
	if timeout <= 0 || timeout > adminUsageTimeout {
		timeout = adminUsageTimeout
	}
	return chSiteEvents{client: client, timeout: timeout, watermarkBudget: watermarkBudget}
}

// chSiteEvents bounds one count by the meter's timeout, as the team page's live count and the events history are.
type chSiteEvents struct {
	client          *chdash.Client
	timeout         time.Duration
	watermarkBudget time.Duration
}

func (e chSiteEvents) SiteEvents(ctx context.Context, siteIDs []string, start, end time.Time) (map[string]int64, error) {
	ctx, cancel := context.WithTimeout(ctx, e.timeout)
	defer cancel()
	return e.client.GetSiteEventsCH(ctx, siteIDs, start, end, database.ReadSnapshotAt(ctx).UTC(), e.watermarkBudget)
}
