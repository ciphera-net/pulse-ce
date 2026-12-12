//go:build !community

package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/messaging"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// "Your workspace has gone quiet": a workspace that HAD data and has stopped
// across every site it owns.
//
// The fourth and last of the lifecycle family, and the only one about something
// that worked and then stopped.
//
// ══════════════════════════════════════════════════════════════════════════
// 🔴 HOW THIS AVOIDS A SECOND EMAIL ABOUT ONE SILENCE
// ══════════════════════════════════════════════════════════════════════════
//
// Design §9b ruled a precedence order with "suppression by org-day:
// install-silent or traffic-fell firing silences this". That check CANNOT be
// implemented here, and the reason is structural: pulse-backend dropped every
// local notification table in its own migration 171, so the only record of what
// was already sent lives in iris. Asking iris per org per pass would put a new
// HTTP coupling on a level-triggered hot path.
//
// 🔑 So the separation is structural, and stronger than the check would have
// been. install-silent fires within 7 days per SITE
// (database.QuietAfterMaxHours); this fires at 60 days across EVERY site in
// the org. For one silence episode those are 53 days or more apart, install-silent's
// own dedup key stops it repeating, and the two cannot fire on the same
// org-day — which satisfies §9b vacuously rather than by remembering to look.
//
// Design: an internal note
// §8 step 9 and §9b.
//
// Since 05-11-2026 Dittofeed's journeys decide WHEN it is due and DeliverLifecycleMessage
// (lifecycle_deliver.go) decides whether and what. This file keeps what that path
// reads: the configuration, the producer and the dedup key.

// LifecycleDormantConfig is everything about WHO is told and WHEN a message counts as due, as
// DeliverLifecycleMessage reads it (LifecycleMessageRules.Dormant).
type LifecycleDormantConfig struct {
	// AfterDays is how long EVERY site in a workspace may be quiet before it is
	// told. Default 60.
	//
	// 🔴 THIS IS A CORRECTNESS CONSTRAINT, NOT A PREFERENCE. install-silent
	// fires at 14 days per site. The gap between that and this is the ONLY
	// thing keeping one silence episode from producing two emails, because the
	// org-day suppression §9b ruled cannot be implemented here (see the file
	// comment). Lowering this toward 14 re-opens exactly the collision the
	// ruling forbids, and nothing downstream would refuse the second send.
	AfterDays int
	// NotBefore is the "only new activity" floor, as a configured fact rather
	// than an emergent property of a window's arithmetic. No workspace whose
	// last event came before this instant is ever told, whatever a journey
	// matches, so a segment widened later cannot silently re-open the blast
	// radius. Required by design §6.3 for every lifecycle type.
	NotBefore time.Time
}

// produceLifecycleDormant produces one "your workspace has gone quiet" for the threshold afterDays, for a
// lifecycle message Dittofeed decided is due (DeliverLifecycleMessage), under the dedup key below.
func produceLifecycleDormant(ctx context.Context, db lifecycleProducer, o database.DormantOrg, afterDays int) error {
	payload, err := json.Marshal(notifications.LifecycleDormantPayload{
		LastEventAt:    o.LastEventAt.UTC().Format(time.RFC3339),
		WindowDays:     afterDays,
		OnlySiteDomain: o.OnlySiteDomain,
	})
	if err != nil {
		return fmt.Errorf("marshal payload: %w", err)
	}
	linkURL := "/sites"
	linkLabel := "check_sites"
	// Fanned out to the whole organisation, and here that is not merely
	// convenient: the fact IS org-level. No SiteID either, deliberately — this
	// event is about the workspace, and attaching one site would let a per-site
	// UI filter surface it as news about that site.
	_, _, err = db.CreateAndFanoutEvent(ctx, o.OrganizationID, notifications.LifecycleDormant,
		payload, &linkURL, &linkLabel,
		messaging.ProduceOpts{
			DedupKey: lifecycleDormantDedupKey(o.OrganizationID, afterDays),
		})
	return err
}

// lifecycleDormantDedupKey is the exactly-once guarantee, spelled out.
//
// 🔑 SCOPED PER (ORGANISATION, WINDOW). The window label is in the key on
// purpose: a workspace that was told at 60 days and is later re-evaluated under
// a longer threshold is a DIFFERENT verdict, and a reader of the ledger must be
// able to tell the two apart. §9b's own wording permits this — "a window label
// (d30) is fine; a date is not".
//
// ⚠️ A WINDOW LABEL IS NOT A DATE, and that distinction is the whole point. `d60`
// is stable however often the message is asked for; `2026-09-20` would change
// daily and produce one email per ask, forever. Nothing time-VARYING may enter
// this key.
func lifecycleDormantDedupKey(orgID string, windowDays int) string {
	return fmt.Sprintf("lifecycle_dormant:%s:d%d", orgID, windowDays)
}
