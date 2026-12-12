//go:build !community

package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/messaging"
	"github.com/ciphera/pulse-backend/internal/notifications"
	"github.com/ciphera/pulse-backend/internal/uptime"
)

// The monitor still down a day after its down email (copy round 8, N3, ruled 07-11-2026; plan
// an internal note). Dittofeed's journey starts on the down email's own event
// and asks 24 hours later with that event's id, the down email's dedup key (uptime_down:<monitor>:<incident start>,
// internal/uptime/checker.go), so each request names one outage: the email goes out only while that same outage is
// still open. A recovery, a new outage, a disabled monitor or a deleted site answers no_longer_true.

// monitorStillDownAfter is how long an outage lasts before the reminder.
const monitorStillDownAfter = 24 * time.Hour

// uptimeStore is what the still-down message reads: the open outage, and who gets the check's emails (round 6's Alerts
// part, the Uptime module's phase 7: the whole team, its admins, one member or nobody).
type uptimeStore interface {
	GetOpenUptimeIncident(ctx context.Context, monitorID string) (*database.OpenUptimeIncident, error)
	UptimeNoticeSiteOf(ctx context.Context, monitorID string) (*database.UptimeNoticeSite, error)
	IsOrgMember(ctx context.Context, orgID, userID string) (bool, error)
}

func deliverMonitorStillDown(ctx context.Context, store lifecycleMessageStore, m LifecycleMessage, now time.Time) (LifecycleDelivery, error) {
	monitorID, started, ok := parseUptimeDownKey(m.MessageID)
	if !ok {
		return LifecycleDelivery{}, fmt.Errorf("%w: a still-down message names its down email's key, not %q", ErrLifecycleBadRequest, m.MessageID)
	}
	inc, err := store.GetOpenUptimeIncident(ctx, monitorID)
	if err != nil {
		return LifecycleDelivery{}, err
	}
	// * The same outage: the key's start is the open episode's to the second (the key is built from it).
	if inc == nil || inc.OrganizationID != m.OrganizationID || inc.StartedAt.Unix() != started {
		return deliverySkipped(SkipNoLongerTrue)
	}
	if now.Add(lifecycleBoundarySlack).Sub(inc.StartedAt) < monitorStillDownAfter {
		return deliverySkipped(SkipTooEarly)
	}
	// * The reminder follows the check's outage emails: to the people they go to, and not at all when they are off.
	site, err := store.UptimeNoticeSiteOf(ctx, monitorID)
	if err != nil {
		return LifecycleDelivery{}, err
	}
	if site == nil {
		return deliverySkipped(SkipNoLongerTrue)
	}
	recipients, send, err := uptime.EmailAudience(ctx, store, site, false)
	if err != nil {
		slog.Error("monitor still down: could not read who gets the check's emails; the whole team gets this one", "monitorID", monitorID, "error", err)
	}
	if !send {
		return deliverySkipped(SkipEmailsOff)
	}
	return deliveryProduced(produceUptimeMonitorStillDown(ctx, store, *inc, recipients))
}

func produceUptimeMonitorStillDown(ctx context.Context, db lifecycleProducer, inc database.OpenUptimeIncident, recipients []messaging.Subject) error {
	payload, err := json.Marshal(notifications.UptimeMonitorStillDownPayload{
		MonitorID: inc.MonitorID,
		SiteID:    inc.SiteID,
		DownSince: inc.StartedAt.UTC(),
		Domain:    inc.Domain,
	})
	if err != nil {
		return fmt.Errorf("marshal payload: %w", err)
	}
	linkURL := fmt.Sprintf("/sites/%s/uptime", inc.SiteID)
	linkLabel := "view_uptime"
	siteID := inc.SiteID
	_, _, err = db.CreateAndFanoutEvent(ctx, inc.OrganizationID, notifications.UptimeMonitorStillDown, payload, &linkURL, &linkLabel,
		messaging.ProduceOpts{DedupKey: uptimeMonitorStillDownDedupKey(inc.MonitorID, inc.StartedAt), SiteID: &siteID, Recipients: recipients})
	return err
}

// uptimeMonitorStillDownDedupKey: one reminder per outage, keyed as its down email is.
func uptimeMonitorStillDownDedupKey(monitorID string, startedAt time.Time) string {
	return fmt.Sprintf("uptime_still_down:%s:%d", monitorID, startedAt.Unix())
}

// parseUptimeDownKey reads the down email's dedup key, "uptime_down:<monitor id>:<incident start, unix seconds>".
func parseUptimeDownKey(key string) (monitorID string, started int64, ok bool) {
	parts := strings.Split(key, ":")
	if len(parts) != 3 || parts[0] != "uptime_down" || parts[1] == "" {
		return "", 0, false
	}
	started, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil || started <= 0 {
		return "", 0, false
	}
	return parts[1], started, true
}
