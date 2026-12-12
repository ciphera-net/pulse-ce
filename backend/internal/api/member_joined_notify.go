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

// memberJoinedStore is what announcing a join needs; *database.Client satisfies it.
type memberJoinedStore interface {
	ListOrgMembers(ctx context.Context, orgID string) ([]database.OrgMember, error)
	CreateAndFanoutEvent(ctx context.Context, organizationID string, typ notifications.NotificationType, payload json.RawMessage,
		linkURL *string, linkLabelKey *string, opts messaging.ProduceOpts) (string, int, error)
}

// announceMemberJoined produces team_member_joined_via_link (copy round 18) to the workspace's owners and admins, named
// one by one, and never to the person who joined, who may have joined as an admin. Never the team fan-out, which an
// empty recipient list would mean, so a workspace with nobody else to tell is told nothing and logged. Who joined is
// never named (Iris holds no names): the payload carries their id, the role the link gave them and the day (UTC), and the
// team page shows the owners and admins who it is. Best-effort like the audit row: the join is committed, and a failed
// email must not fail it. One email per join: the key carries the join's instant, so leaving and joining again is
// another join to know about.
func announceMemberJoined(ctx context.Context, db memberJoinedStore, orgID, userID, role string, now time.Time) {
	members, err := db.ListOrgMembers(ctx, orgID)
	if err != nil {
		slog.Error("member joined: could not list the team; nobody told", "error", err, "org_id", orgID)
		return
	}
	var to []messaging.Subject
	for _, m := range members {
		if m.UserID != userID && (m.RoleSlug == "owner" || m.RoleSlug == "admin") {
			to = append(to, messaging.Subject{SubjectType: "ciphera_user", SubjectRef: m.UserID})
		}
	}
	if len(to) == 0 {
		slog.Warn("member joined: the team has no other owner or admin to tell", "org_id", orgID)
		return
	}
	payload, err := json.Marshal(notifications.TeamMemberJoinedViaLinkPayload{
		UserID:   userID,
		Role:     role,
		JoinedOn: now.UTC().Format(time.DateOnly),
	})
	if err != nil {
		slog.Error("failed to marshal the member joined notification", "error", err, "org_id", orgID)
		return
	}
	linkURL, linkLabel := "/settings/organization/members", "view_team"
	dedup := "team_member_joined_via_link:" + orgID + ":" + userID + ":" + strconv.FormatInt(now.UnixNano(), 10)
	if _, _, err := db.CreateAndFanoutEvent(ctx, orgID, notifications.TeamMemberJoinedViaLink, payload, &linkURL, &linkLabel,
		messaging.ProduceOpts{DedupKey: dedup, Recipients: to}); err != nil {
		slog.Error("failed to announce a member who joined by invite link", "error", err, "org_id", orgID)
	}
}
