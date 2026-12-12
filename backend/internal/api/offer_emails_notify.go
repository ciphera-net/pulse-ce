//go:build !community

package api

import (
	"context"
	"encoding/json"
	"log/slog"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/messaging"
	"github.com/ciphera/pulse-backend/internal/notifications"
	"github.com/ciphera/pulse-backend/internal/permissions"
)

// offerNoticeStore is what announcing an offer needs; *database.Client satisfies it.
type offerNoticeStore interface {
	ListOrgMembersWithPermission(ctx context.Context, orgID, perm string) ([]string, error)
	CreateAndFanoutEvent(ctx context.Context, organizationID string, typ notifications.NotificationType, payload json.RawMessage,
		linkURL *string, linkLabelKey *string, opts messaging.ProduceOpts) (string, int, error)
}

// announceOfferMade produces billing_offer_made when an offer is stored (ruling D19, copy round 28): to everyone in the
// team whose role grants billing.manage, named one by one (ruling D22), never the team fan-out, which an empty
// recipient list would mean. A team with nobody who manages billing is told nothing and logged. The payload carries the
// offer's terms as stored; the key carries the offer id, so one offer is one email.
//
// Best-effort: the offer is stored and audited, so a failed email must not fail the route (the operator would retry a
// write that already happened and meet "this team already has an open offer").
func announceOfferMade(ctx context.Context, db offerNoticeStore, offer *database.BillingOffer) {
	managers, err := db.ListOrgMembersWithPermission(ctx, offer.OrganizationID, string(permissions.BillingManage))
	if err != nil {
		slog.Error("offer made: could not list who manages billing; nobody told", "error", err,
			"orgID", offer.OrganizationID, "offerID", offer.ID)
		return
	}
	if len(managers) == 0 {
		slog.Warn("offer made: nobody in the team can manage billing; nobody told",
			"orgID", offer.OrganizationID, "offerID", offer.ID)
		return
	}
	to := make([]messaging.Subject, 0, len(managers))
	for _, userID := range managers {
		to = append(to, messaging.Subject{SubjectType: messaging.SubjectTypeUser, SubjectRef: userID})
	}
	payload, err := json.Marshal(offer.EmailPayload())
	if err != nil {
		slog.Error("offer made: could not marshal the notification", "error", err, "orgID", offer.OrganizationID, "offerID", offer.ID)
		return
	}
	linkURL, linkLabel := "/settings/organization/billing", "view_billing"
	if _, _, err := db.CreateAndFanoutEvent(ctx, offer.OrganizationID, notifications.BillingOfferMade, payload, &linkURL, &linkLabel,
		messaging.ProduceOpts{DedupKey: "billing_offer_made:" + offer.ID, Recipients: to}); err != nil {
		slog.Error("offer made: failed to announce the offer", "error", err, "orgID", offer.OrganizationID, "offerID", offer.ID)
	}
}
