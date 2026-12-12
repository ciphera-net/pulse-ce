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

// The D7 nudge: a workspace that has existed for a few days and still has no
// site, told so once.
//
// Audited 04-09-2026 ("nothing in the estate can contact a site-less org,
// ever") and decided 09-09 — deliberately NOT a welcome email,
// which lands minutes after the verification code and changes nothing about
// reaching somebody later. Design, and the reasoning behind every number here:
// an internal note
//
// Since 05-11-2026 Dittofeed's journeys decide WHEN the nudge is due and DeliverLifecycleMessage
// (lifecycle_deliver.go) decides whether and what. This file keeps what that path
// reads: the configuration, the producer and the dedup keys.
const (
	// The steps the nudge has. The number rides in the payload AND in the
	// dedup key, so each is its own exactly-once event and a later one can be
	// added without colliding with what already went out.
	//
	// Step 2 shipped 20-09-2026 (design §8 step 4). It had been possible from
	// the day this type shipped — the payload reserved `step` for it — and cost
	// a render branch in iris plus a second window in the job that then ran.
	lifecycleNudgeStep  = 1
	lifecycleNudgeStep2 = 2
)

// LifecycleNudgeConfig is everything about WHO gets nudged and WHEN a nudge counts as due, as
// DeliverLifecycleMessage reads it (LifecycleMessageRules.Nudge). All of it is configuration rather than
// constants, because every one of these is a value somebody will want to change without a deploy of new logic.
type LifecycleNudgeConfig struct {
	// AfterDays is how long a workspace may sit with no site before it is
	// told. Ruling 09-09-2026: 3.
	AfterDays int
	// WindowDays is how far past AfterDays a workspace stayed eligible for the hourly job that selected by
	// window: outage tolerance, and (with NotBefore) what stopped a backfill blast. The message path applies
	// no upper bound (when to send is the journey's decision), so one reader is left: step2Enabled keeps
	// step 2's delay clear of AfterDays+WindowDays.
	WindowDays int
	// Step2AfterDays is when the SECOND message goes out, counted the same way
	// as AfterDays. Zero DISABLES step 2 entirely, which is the default and the
	// state every deployment starts in — a second message to somebody who has
	// already ignored one is a decision, so it is opt-in rather than something
	// that begins the moment this code ships.
	//
	// 🔴 IT MUST BE GREATER THAN AfterDays + WindowDays, or step2Enabled keeps
	// step 2 off: the two windows would OVERLAP, and a workspace inside the
	// overlap would be due both messages in the same pass. There is no
	// arrangement of these numbers where overlapping is what somebody meant.
	Step2AfterDays int
	// NotBefore is the "only new workspaces" floor, as a configured fact
	// rather than an emergent property of a window's arithmetic. Ruling 09-09-2026:
	// only new orgs get it. No workspace whose owner joined before this
	// instant is ever nudged, whatever a journey matches — so a segment widened
	// later cannot silently re-open the blast radius.
	NotBefore time.Time
	// ExcludedOwnerIDs are people who must never receive this. Ships EMPTY:
	// nobody is excluded, so that receiving the first one was the acceptance
	// test. It exists for the day a real cohort arrives with a
	// friend in it. The failure mode of an exclusion list is that nobody
	// remembers it is there — the discipline activation-report.sh was
	// rewritten to follow on 05-09.
	ExcludedOwnerIDs []string
}

// step2Enabled reports whether a second message is configured AND its window is
// clear of step 1's.
//
// 🔴 THE OVERLAP CHECK IS NOT A FORMALITY. Step 1 covers joined_at in
// [now-After-Window, now-After). Step 2 covers the same shape further back. If
// Step2AfterDays <= AfterDays+WindowDays the two ranges intersect, and a
// workspace inside the intersection gets BOTH emails on the SAME pass — two
// messages about the same fact, minutes apart. The dedup keys differ by step,
// so nothing downstream would refuse them. (Those were the hourly job's
// windows; the rule is kept as it was, so a configuration that was refused
// stays refused.)
func (c LifecycleNudgeConfig) step2Enabled() bool {
	return c.Step2AfterDays > 0 && c.Step2AfterDays > c.AfterDays+c.WindowDays
}

// produceLifecycleNoSite produces one nudge, for a lifecycle message Dittofeed decided is due
// (DeliverLifecycleMessage), under the dedup key below.
func produceLifecycleNoSite(ctx context.Context, db lifecycleProducer, o database.SiteLessOrg, days, step int) error {
	payload, err := json.Marshal(notifications.LifecycleNoSitePayload{
		DaysSinceCreated: days,
		Step:             step,
	})
	if err != nil {
		return fmt.Errorf("marshal payload: %w", err)
	}
	linkURL := "/sites/new"
	linkLabel := "add_first_site"
	// 🔴 ADDRESSED TO THE OWNER, not fanned out to the organisation. Adding a
	// site is an owner action, so telling every member is noise sent to people
	// who cannot act on it. Today every site-less workspace has exactly one
	// member and the two selectors are indistinguishable — which is precisely
	// why this has to be written down now rather than discovered by the first
	// workspace that has two.
	_, _, err = db.CreateAndFanoutEvent(ctx, o.OrganizationID, notifications.LifecycleNoSite,
		payload, &linkURL, &linkLabel,
		messaging.ProduceOpts{
			DedupKey:   lifecycleDedupKeyFor(o.OrganizationID, step),
			Recipients: []messaging.Subject{{SubjectType: "ciphera_user", SubjectRef: o.OwnerUserID}},
		})
	return err
}

// lifecycleDedupKey is the exactly-once guarantee, spelled out.
//
// Scoped per organization AND per step: the same workspace can be told once
// about having no site, and once more under a different key for step 2. Iris
// enforces it with a UNIQUE INDEX, so it holds across replicas and restarts
// rather than only within one process.
//
// ⚠️ Do NOT put a date, a day count or anything else time-varying in here. A
// message can be asked for more than once (a journey asking twice) and the same
// workspace is judged each time; a key that changes with time would produce a
// nudge per ask, which is exactly the failure the key exists to prevent.
func lifecycleDedupKey(orgID string) string {
	return lifecycleDedupKeyFor(orgID, lifecycleNudgeStep)
}

// lifecycleDedupKeyFor is the general form. The step is part of the key, which
// is what lets a second message exist at all: same workspace, different key,
// so iris's unique index admits it exactly once and refuses a third attempt.
//
// ⚠️ Changing how a step's key is SPELLED re-sends that step to everybody who
// already had it. The keys are permanent, not a formatting choice.
func lifecycleDedupKeyFor(orgID string, step int) string {
	return fmt.Sprintf("lifecycle_no_site:%s:s%d", orgID, step)
}
