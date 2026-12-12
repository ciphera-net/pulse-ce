package api

import (
	"context"
	"log/slog"
	"time"

	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/gin-gonic/gin"
)

// pushOrgMembershipToIris is the §9 FAST PATH: after a member mutation, the
// org's FULL membership set is pushed through the ghost gate. Detached and
// best-effort — the 15-minute reconcile sweep is the truth path that repairs
// anything this misses, so a failed push costs freshness, never correctness.
//
// PULSE-92 (§3): every Phase 5 membership-changing route calls this same
// helper, so pulse_iris_membership_push_total{outcome} is one series that
// answers the cutover's own verification question regardless of which route
// fired the push. Moved here from members_internal.go (PULSE-94 Phase 7),
// which held only the legacy /internal/organizations/* write handlers this
// phase deletes; this is the one thing from that file that survives them.
func pushOrgMembershipToIris(c *gin.Context, memberSync MembershipPusher, orgID string) {
	if !configured(memberSync) {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.Request.Context()), 20*time.Second)
	go func() {
		defer cancel()
		if err := memberSync.PushOrgMembers(ctx, orgID); err != nil {
			slog.Warn("iris member fast-path push failed (reconcile will repair)", "org_id", orgID, "error", err)
			metrics.IrisMembershipPushTotal.WithLabelValues("error").Inc()
			return
		}
		metrics.IrisMembershipPushTotal.WithLabelValues("ok").Inc()
	}()
}
