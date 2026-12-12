//go:build !community

package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/jobs"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// lifecycleMessageRequest is what Dittofeed's webhook template sends (plan
// an internal note, "Message path: the build"). Ids only: the
// workspace is the Dittofeed user id, the site comes from the pending_site_id trait. Unknown fields are refused,
// so a template mistake is a visible 422 and not a silently ignored field.
type lifecycleMessageRequest struct {
	Type        string `json:"type"`
	WorkspaceID string `json:"workspace_id"`
	SiteID      string `json:"site_id,omitempty"`
	Step        int    `json:"step,omitempty"`
	// MessageID is a routed message's dedup key or the latency probe's id, from {{ tags.triggeringMessageId }}
	// (plan "Phase 5 step 2 and Waves 2–3: the build"); empty for a lifecycle type.
	MessageID string `json:"message_id,omitempty"`
}

// maxLifecycleMessageBytes bounds the body: a message is four short fields.
const maxLifecycleMessageBytes = 4 << 10

// LifecycleMessagesHandler answers POST /internal/lifecycle/v1/messages, a lifecycle message Dittofeed decided is
// due. deliver is jobs.DeliverLifecycleMessage bound to the database, the kill switches and the lifecycle rules.
//
// Answers, and why each: 202 produced (an Iris duplicate included: the original already went out); 200 skipped,
// with the reason (the fact no longer holds, a kill switch, a rule); 422 a malformed message; 404 an unknown
// workspace; 500 anything else. 🔴 Dittofeed does not retry an HTTP failure (it ends the journey at that node), so
// nothing true may fail: a transient Iris outage is not an error here, it is spooled to the outbox and answered
// 202.
func LifecycleMessagesHandler(deliver func(context.Context, jobs.LifecycleMessage) (jobs.LifecycleDelivery, error)) gin.HandlerFunc {
	return func(c *gin.Context) {
		messageID := c.GetHeader("df-message-id") // * Dittofeed's own id, for the log only
		var req lifecycleMessageRequest
		dec := json.NewDecoder(io.LimitReader(c.Request.Body, maxLifecycleMessageBytes))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			lifecycleMessageRefused(c, req.Type, "malformed", http.StatusUnprocessableEntity, "malformed message: "+err.Error())
			return
		}
		if _, err := uuid.Parse(req.WorkspaceID); err != nil {
			lifecycleMessageRefused(c, req.Type, "malformed", http.StatusUnprocessableEntity, "workspace_id is not a uuid")
			return
		}
		if req.SiteID != "" {
			if _, err := uuid.Parse(req.SiteID); err != nil {
				lifecycleMessageRefused(c, req.Type, "malformed", http.StatusUnprocessableEntity, "site_id is not a uuid")
				return
			}
		}

		d, err := deliver(c.Request.Context(), jobs.LifecycleMessage{
			Type:           notifications.NotificationType(req.Type),
			OrganizationID: req.WorkspaceID,
			SiteID:         req.SiteID,
			Step:           req.Step,
			MessageID:      req.MessageID,
		})
		switch {
		case errors.Is(err, jobs.ErrLifecycleBadRequest):
			lifecycleMessageRefused(c, req.Type, "malformed", http.StatusUnprocessableEntity, err.Error())
			return
		case errors.Is(err, database.ErrNoSuchWorkspace):
			lifecycleMessageRefused(c, req.Type, "no_such_workspace", http.StatusNotFound, "not found")
			return
		case err != nil:
			metrics.LifecycleMessages.WithLabelValues(lifecycleTypeLabel(req.Type), "error", "").Inc()
			slog.Error("lifecycle message: could not deliver", "type", req.Type, "organizationID", req.WorkspaceID,
				"siteID", req.SiteID, "step", req.Step, "messageID", req.MessageID, "dfMessageID", messageID, "error", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "could not deliver"})
			return
		case d.Produced:
			metrics.LifecycleMessages.WithLabelValues(lifecycleTypeLabel(req.Type), "produced", "").Inc()
			slog.Info("lifecycle message produced", "type", req.Type, "organizationID", req.WorkspaceID,
				"siteID", req.SiteID, "step", req.Step, "messageID", req.MessageID, "dfMessageID", messageID)
			c.JSON(http.StatusAccepted, gin.H{"outcome": "produced"})
			return
		}
		metrics.LifecycleMessages.WithLabelValues(lifecycleTypeLabel(req.Type), "skipped", d.Skipped).Inc()
		slog.Info("lifecycle message skipped", "type", req.Type, "organizationID", req.WorkspaceID,
			"siteID", req.SiteID, "step", req.Step, "messageID", req.MessageID, "reason", d.Skipped, "dfMessageID", messageID)
		c.JSON(http.StatusOK, gin.H{"outcome": "skipped", "reason": d.Skipped})
	}
}

func lifecycleMessageRefused(c *gin.Context, typ, reason string, status int, message string) {
	metrics.LifecycleMessages.WithLabelValues(lifecycleTypeLabel(typ), "refused", reason).Inc()
	slog.Warn("lifecycle message refused", "type", typ, "status", status, "reason", message,
		"dfMessageID", c.GetHeader("df-message-id"))
	c.JSON(status, gin.H{"error": message})
}

// lifecycleTypeLabel keeps the metric's type label to the types the message path delivers: anything else a caller
// sends is "other", so a malformed request cannot mint a series.
func lifecycleTypeLabel(typ string) string {
	switch notifications.NotificationType(typ) {
	case notifications.LifecycleNoSite, notifications.LifecycleFirstData,
		notifications.LifecycleInstallStalled, notifications.LifecycleInstallNote, notifications.LifecycleInstallFinal,
		notifications.LifecycleInstallLive, notifications.LifecycleInstallLast,
		notifications.LifecycleDormant,
		notifications.BillingPlanEnding, notifications.BillingRenewalUpcoming, notifications.SiteInstallStillSilent,
		notifications.SiteIntegrationStopped, notifications.SiteIntegrationReady, notifications.BillingPaymentReminder,
		notifications.LifecycleWelcomeNote, notifications.UptimeMonitorStillDown, notifications.BillingCardExpiring,
		notifications.BillingOfferEnding,
		jobs.MessageTypeRouted, jobs.MessageTypeProbe:
		return typ
	}
	return "other"
}
