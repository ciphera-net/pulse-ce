package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"strconv"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/messaging"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// shareLinkStore is what announcing a dashboard shared by link needs; *database.Client satisfies it.
type shareLinkStore interface {
	ListOrgMembers(ctx context.Context, orgID string) ([]database.OrgMember, error)
	CreateAndFanoutEvent(ctx context.Context, organizationID string, typ notifications.NotificationType, payload json.RawMessage,
		linkURL *string, linkLabelKey *string, opts messaging.ProduceOpts) (string, int, error)
}

// shareLinkSwitchedOn reports whether a site update turned sharing by link on: off before, on after. A save that leaves
// it on (any settings tab PUTs the whole site) tells nobody again.
func shareLinkSwitchedOn(before, after bool) bool { return !before && after }

// announceShareLinkEnabled produces site_share_link_enabled (copy round 9, N6) to the workspace's owner and admins,
// named one by one: never the team fan-out, which an empty recipient list would mean, so a workspace with neither is
// told nothing and logged. Whoever switched it on is never named (Iris holds no names); the day is the site's own.
// Best-effort: the change is saved, and a failed email must not fail it.
func announceShareLinkEnabled(ctx context.Context, db shareLinkStore, site *database.Site, now time.Time) {
	if site == nil || site.OrganizationID == nil || *site.OrganizationID == "" {
		return
	}
	orgID := *site.OrganizationID
	members, err := db.ListOrgMembers(ctx, orgID)
	if err != nil {
		slog.Error("share link enabled: could not list the team; nobody told", "error", err, "site_id", site.ID)
		return
	}
	var to []messaging.Subject
	for _, m := range members {
		if m.RoleSlug == "owner" || m.RoleSlug == "admin" {
			to = append(to, messaging.Subject{SubjectType: "ciphera_user", SubjectRef: m.UserID})
		}
	}
	if len(to) == 0 {
		slog.Warn("share link enabled: the team has no owner or admin to tell", "site_id", site.ID, "org_id", orgID)
		return
	}
	payload, err := json.Marshal(notifications.SiteShareLinkEnabledPayload{
		SiteID:    site.ID,
		Domain:    site.Domain,
		EnabledOn: now.In(database.SiteLocation(site)).Format(time.DateOnly),
	})
	if err != nil {
		slog.Error("failed to marshal the share link notification", "error", err, "site_id", site.ID)
		return
	}
	linkURL, linkLabel := "/sites/"+site.ID+"/settings?tab=visibility", "view_sharing"
	siteID := site.ID
	// One email per switch: turned off and on again is another link to know about.
	dedup := "site_share_link_enabled:" + site.ID + ":" + strconv.FormatInt(now.UnixNano(), 10)
	if _, _, err := db.CreateAndFanoutEvent(ctx, orgID, notifications.SiteShareLinkEnabled, payload, &linkURL, &linkLabel,
		messaging.ProduceOpts{DedupKey: dedup, SiteID: &siteID, Recipients: to}); err != nil {
		slog.Error("failed to announce a dashboard shared by link", "error", err, "site_id", site.ID)
	}
}
