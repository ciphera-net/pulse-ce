//go:build !community

package jobs

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/ingestdrops"
	"github.com/ciphera/pulse-backend/internal/messaging"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// "Pulse has not heard from your site": a site that was added and has never
// sent an event.
//
// 🔑 THE GAP BETWEEN THE OTHER TWO. no_site is "there is nothing to measure",
// install_silent is "something was measured and stopped", and this is
// "something was added and never started". The install-silent detector
// structurally cannot see it — ListStalledSites requires first_event_at IS NOT
// NULL, because measuring a thing going quiet needs a before.
//
// ⚠️ PER SITE, unlike every other lifecycle type here. A workspace can add three
// sites and get exactly one of them wrong; the message names the one that is
// wrong, so the candidate row, the payload and the dedup key are all
// site-scoped. That is correct here and would be a bug for first-data.
//
// Design: an internal note §8 step 5.
//
// Since 05-11-2026 Dittofeed's journeys decide WHEN it is due and DeliverLifecycleMessage
// (lifecycle_deliver.go) decides whether and what. This file keeps what that path
// reads: the configuration, the traffic classification, the producer and the dedup key.

// LifecycleInstallStalledConfig is everything about WHO is told and WHEN a message counts as due, as
// DeliverLifecycleMessage reads it (LifecycleMessageRules.InstallStalled), for the install email, the install note and
// the reminders of day 14, 30 and 60.
type LifecycleInstallStalledConfig struct {
	// AfterHours is how long a site may sit with no event before its owner is
	// told. 🔴 UNLIKE first-data, THIS ONE MUST WAIT. A site added at 14:00 and
	// installed at 14:30 is not a stalled install, it is somebody working; a
	// message in between would be wrong AND annoying. 48h is the code default,
	// long enough that a normal setup finishes inside it; production runs 24h
	// (LIFECYCLE_INSTALL_STALLED_AFTER_HOURS=24 in the Infra manifest).
	AfterHours int
	// NotBefore is the "only new sites" floor, as a configured fact rather than
	// an emergent property of a window's arithmetic. No site created before this
	// instant is ever told about, whatever a journey matches, so a segment
	// widened later cannot silently re-open the blast radius. Required by
	// design §6.3 for every lifecycle type.
	NotBefore time.Time
	// NoteAfterDays is how long after a site was added the install note may go (lifecycle_install_note, asked
	// for by Dittofeed's install journey): day 4 in production (LIFECYCLE_INSTALL_NOTE_AFTER_DAYS=4 in the Infra
	// manifest), day 7 by the code default. A message asked for earlier is skipped (too_early). Zero means the
	// note is not configured, and its messages are skipped (not_configured).
	NoteAfterDays int
	// FinalAfterDays is how long after a site was added the last reminder may go (lifecycle_install_final, asked for
	// by Dittofeed's day-14 journey). Earlier is skipped (too_early); zero means it is not configured, and its
	// messages are skipped (not_configured).
	FinalAfterDays int
	// LiveAfterDays and LastAfterDays are how long after a site was added the install reminders of day 30 and day 60
	// may go (lifecycle_install_live and lifecycle_install_last, asked for by Dittofeed's day-30 and day-60 journeys,
	// copy round 22). Earlier is skipped (too_early); zero means the reminder is not configured, and its messages are
	// skipped (not_configured). Day 30 stands down once LastAfterDays has passed (superseded): day 60 is due instead.
	LiveAfterDays int
	LastAfterDays int
}

// installTraffic is what reached Pulse from a candidate site, and it decides the message.
//
// 🔴 first_event_at IS NULL CANNOT TELL THESE APART, and until 04-11-2026 all of them were told "the tracking
// snippet is missing from the page". One site sent 87 events in two sessions, every one quarantined because the
// browser declared itself headless, and its owner got that sentence about a snippet that worked (audit D4,
// an internal note).
type installTraffic string

const (
	// Nothing from the site reached ingest: the script is not on its pages, the site is not live, or nobody has
	// opened it. The one case the original message was written for.
	installTrafficNone installTraffic = "none"
	// Events reached ingest and every one was filtered (Cerberus, the site's own page rules, test traffic). The
	// snippet works, so the message says what Pulse filtered instead of what the person did wrong.
	installTrafficFiltered installTraffic = "filtered"
	// Events reached ingest and the workspace's limit or a rate limit refused them. The install works, and the
	// usage email already says why nothing is counted, so nothing is sent.
	installTrafficRefused installTraffic = "refused"
	// The site is verified, so an event reached ingest, yet nothing was stored and no drop was recorded. Nothing
	// true can be said about it, so nothing is sent; it is logged as a warning because it should not happen.
	installTrafficUnexplained installTraffic = "unexplained"
)

// refusingReasons are the drops that say the WORKSPACE refused the event, not the site's install or its traffic.
var refusingReasons = []ingestdrops.Reason{
	ingestdrops.ReasonOverHardCeiling,
	ingestdrops.ReasonSiteRateLimit,
	ingestdrops.ReasonSessionRateLimit,
}

// classifyInstallTraffic decides what reached Pulse from a never-started site, and for a filtered one, the
// customer-safe class of filter ("automated", "page_rules" or "other").
//
// A refusal outranks a filter. Ingest checks the ceiling before Cerberus, so while a workspace is over it every
// event is refused unread, and "every visit came from an automated browser" would be a guess about events nobody
// looked at.
//
// The named classes need EVERY dropped event to share them. A site with 80 quarantined events and 5 excluded by
// a page rule is "other": "every one came from an automated browser" would be false for five of them.
func classifyInstallTraffic(si database.StalledInstall) (installTraffic, string) {
	for _, r := range refusingReasons {
		if si.Dropped[string(r)] > 0 {
			return installTrafficRefused, ""
		}
	}
	var total int64
	for _, n := range si.Dropped {
		total += n
	}
	if total == 0 {
		if si.Verified {
			return installTrafficUnexplained, ""
		}
		return installTrafficNone, ""
	}
	// * Automated: the previous bot filter's quarantine and the current one's request rules (bot_*),
	// * which count a filtered request at ingest instead of storing it. Both mean every event came from
	// * a browser the filter judged automated.
	automated := si.Dropped[string(ingestdrops.ReasonQuarantined)]
	for _, r := range ingestdrops.BotReasons {
		automated += si.Dropped[string(r)]
	}
	switch total {
	case automated:
		return installTrafficFiltered, "automated"
	case si.Dropped[string(ingestdrops.ReasonPageRuleExclude)]:
		return installTrafficFiltered, "page_rules"
	}
	return installTrafficFiltered, "other"
}

// produceLifecycleInstallStalled produces one "Pulse has not heard from your site", for a lifecycle message
// Dittofeed decided is due (DeliverLifecycleMessage), under the dedup key below.
func produceLifecycleInstallStalled(ctx context.Context, db lifecycleProducer, o database.StalledInstall, traffic installTraffic, filterReason string, add installReminderAdditions) error {
	p := notifications.LifecycleInstallStalledPayload{
		SiteID:        o.SiteID,
		SiteCreatedAt: o.CreatedAt.UTC().Format(time.RFC3339),
		Domain:        o.Domain,
		Traffic:       string(traffic),
		FilterReason:  filterReason,
	}
	// * The setup-flow beta's additions (install_reminder_look.go): the zero value adds nothing.
	add.apply(&p)
	payload, err := json.Marshal(p)
	if err != nil {
		return fmt.Errorf("marshal payload: %w", err)
	}
	linkURL := "/sites/" + o.SiteID
	linkLabel := "check_install"
	if traffic == installTrafficFiltered {
		// The install works; there is nothing to check. The dashboard is where a person's visit shows up.
		linkLabel = "open_dashboard"
	}
	siteID := o.SiteID
	// Fanned out to the whole organisation, same as first-data: whoever pasted
	// the snippet is the person who can fix it, and that is not reliably the
	// owner. Leaving Recipients empty is how that is expressed.
	_, _, err = db.CreateAndFanoutEvent(ctx, o.OrganizationID, notifications.LifecycleInstallStalled,
		payload, &linkURL, &linkLabel,
		messaging.ProduceOpts{
			DedupKey: lifecycleInstallStalledDedupKey(o.SiteID),
			SiteID:   &siteID,
		})
	return err
}

// lifecycleInstallStalledDedupKey is the exactly-once guarantee, spelled out.
//
// 🔑 SCOPED PER SITE, and this is the one place in the lifecycle family where a
// site id in the key is CORRECT rather than the bug it would be elsewhere. The
// message is about one site being wrong; a workspace with three sites and two
// bad snippets must hear about both. first-data is the opposite case — there, a
// per-site key would re-fire on every new site a workspace ever added.
//
// ⚠️ Nothing time-varying, as everywhere else in this family. A message can be
// asked for more than once and the same site is judged each time; a key carrying
// a date or an age would produce one email per ask, forever.
func lifecycleInstallStalledDedupKey(siteID string) string {
	return fmt.Sprintf("lifecycle_install_stalled:%s", siteID)
}
