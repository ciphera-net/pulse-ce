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

// "Your first data arrived": the one moment in onboarding where the product has
// unambiguously good news, told once per workspace.
//
// It exists because of a measurement rather than a theory. On 19-09-2026 a real
// stranger signed up, installed the tracking script, had data land, used the
// product for about two hours across two projects and deleted everything. The
// first complete signup -> use -> churn ever observed, and Pulse said nothing to
// that person at any point: there is no "first data" type in the catalogue, for anybody.
// Design and the reasoning behind every number here:
// an internal note
//
// Since 05-11-2026 Dittofeed's journeys decide WHEN it is due and DeliverLifecycleMessage
// (lifecycle_deliver.go) decides whether and what. This file keeps what that path
// reads: the configuration, the producer and the dedup key.

// LifecycleFirstDataConfig is everything about WHO is told and WHEN a message counts as due, as
// DeliverLifecycleMessage reads it (LifecycleMessageRules.FirstData).
type LifecycleFirstDataConfig struct {
	// WindowDays is how far back a workspace's first data may have landed for
	// the message to still go (SkipNotRecent beyond it).
	//
	// 🔴 THERE IS NO AfterDays HERE, and its absence is the point. The nudge
	// waits three days because "you have no site" is only true after a delay.
	// This message is about something that just happened, and delaying it works
	// against the entire reason the type exists.
	//
	// 🔴 WindowDays IS ALSO WHAT STOPS A BACKFILL BLAST. Without an upper bound
	// on age, a journey could ask for it for every organisation that has ever
	// received data, from the same sending identity that carries OTP and
	// payment-failed mail.
	WindowDays int
	// NotBefore is the "only new data" floor, as a configured fact rather than
	// an emergent property of the window's arithmetic. No workspace whose first
	// data landed before this instant is ever told, whatever WindowDays
	// says, so widening the window later cannot silently re-open the blast
	// radius. Required by design §6.3 for every lifecycle type.
	NotBefore time.Time
}

// produceLifecycleFirstData produces one "your first data arrived", for a lifecycle message Dittofeed
// decided is due (DeliverLifecycleMessage), under the dedup key below.
func produceLifecycleFirstData(ctx context.Context, db lifecycleProducer, o database.OrgFirstData, weeklySummary bool) error {
	payload, err := json.Marshal(notifications.LifecycleFirstDataPayload{
		SiteID:         o.SiteID,
		FirstEventAt:   o.FirstEventAt.UTC().Format(time.RFC3339),
		Domain:         o.Domain,
		WeeklySummary:  weeklySummary,
		OnlySiteDomain: o.OnlySiteDomain,
	})
	if err != nil {
		return fmt.Errorf("marshal payload: %w", err)
	}
	linkURL := "/sites/" + o.SiteID
	linkLabel := "open_dashboard"
	siteID := o.SiteID
	// 🔴 FANNED OUT TO THE WHOLE ORGANISATION, deliberately, and this is the
	// OPPOSITE of the nudge above. Ruling D10, 20-09-2026: "your data
	// arrived" is news for everybody who worked on the install, where "you have
	// no site" is an owner chore nobody else can action.
	//
	// 🔑 Leaving Recipients EMPTY is how that is expressed: the chokepoint then
	// defaults to FanOutOrg: true and iris resolves live membership itself.
	// That is also why this type cannot reproduce pulse-backend#574, where the
	// nudge wanted owner-only and the hard-coded FanOutOrg silently mailed
	// every member. Here the hard-coded behaviour IS the intended behaviour.
	_, _, err = db.CreateAndFanoutEvent(ctx, o.OrganizationID, notifications.LifecycleFirstData,
		payload, &linkURL, &linkLabel,
		messaging.ProduceOpts{
			DedupKey: lifecycleFirstDataDedupKey(o.OrganizationID),
			SiteID:   &siteID,
		})
	return err
}

// lifecycleFirstDataDedupKey is the exactly-once guarantee, spelled out.
//
// Scoped per ORGANISATION and nothing else. There is no step suffix because
// there is no sequence: this fires once in a workspace's life, the first time
// any of its sites reports data. Iris enforces it with a UNIQUE INDEX, so it
// holds across replicas and restarts rather than only within one process.
//
// ⚠️ Do NOT put a date, a site id, or anything else time-varying or per-site in
// here. A message can be asked for more than once and the same workspace is
// judged each time; a key that changes with time would produce one email per
// ask, and a key scoped per site would fire again for every new site the
// workspace ever adds. Both are exactly the failure the key exists to prevent.
func lifecycleFirstDataDedupKey(orgID string) string {
	return fmt.Sprintf("lifecycle_first_data:%s", orgID)
}
