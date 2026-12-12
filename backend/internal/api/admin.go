//go:build !community

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	billingpkg "github.com/ciphera/pulse-backend/internal/billing"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/iris"
	"github.com/ciphera/pulse-backend/internal/messaging"
	"github.com/ciphera/pulse-backend/internal/notifications"
	"github.com/gin-gonic/gin"
)

// AdminMiddleware, isAdmin and AdminMeHandler were REMOVED in P3 (27-08-2026)
// along with the /api/admin group they gated. The allowlist they read
// (PULSE_ADMIN_USER_IDS) is gone from config too.
//
// 🔑 Every handler below survives and is reachable ONLY through
// /internal/admin, behind INTERNAL_SECRET, which is how Warden drives them.
// Nothing here is authenticated by a user session any more, which is why writes
// take X-Operator-Id: there is no authenticated user to attribute them to.

// mergeAdminOrgDirectoryFields returns one row of GET /internal/admin/orgs:
// a billing row's own fields, plus, since Phase 3 (PULSE-90, design §7),
// four keys — `name`, `slug`, `organization_created_at`,
// `onboarding_completed_at` — from Pulse's own copy of ciphera-id's
// organizations table (internal/database/organizations.go — still a MIRROR
// kept in sync by the 60s poller in internal/jobs until Phase 5 makes Pulse
// the writer instead; an internal note
// §7). Warden used to merge these from ciphera-id's own directory route at
// read time; from this phase it reads them from here, and that ID-side
// route loses its last caller.
//
// It round-trips the billing row through JSON rather than embedding it in a
// tagged struct: OrganizationBilling has its OWN per-field `omitempty` rules,
// and re-declaring them on an embedding wrapper is a second place they can
// drift. The round trip decodes into json.RawMessage values, never `any`:
// a generic `any` decode turns every number into a float64, which silently
// rounds an int64 above 2^53, whereas raw messages carry each field's
// encoded bytes through untouched.
//
// 🔴 THE FOUR KEYS ARE MERGED, NEVER STRUCT-TAGGED WITH `omitempty` ON THEIR
// OWN VALUES. `onboarding_completed_at` is a genuinely nullable timestamp —
// even when a directory row EXISTS, a team that has never created a site has
// no onboarding stamp — so a nil value for it must publish as the key
// `null`, not as an absent key: an absent key is reserved for the OTHER
// case, where Pulse has no directory row for this id at all (a team created
// in the last 60s, before the poller has copied it). Conflating the two
// with a per-field omitempty tag would make "no stamp yet" indistinguishable
// from "not copied yet" — exactly the bug a first version of this had.
// A row with no directory entry omits all four keys; the row's own existing
// keys — including OrganizationBilling's `created_at`, the BILLING row's own
// creation — are untouched.
//
// `organization_created_at` is deliberately its own key, not `created_at`:
// that name is already OrganizationBilling's, and means something else (when
// the row admin sees WAS billed, not when the team itself was created) —
// colliding the two would silently overwrite whichever the JSON encoder
// visited second.
func mergeAdminOrgDirectoryFields(billing *database.OrganizationBilling, directory map[string]database.OrganizationDirectoryRow) (map[string]json.RawMessage, error) {
	raw, err := json.Marshal(billing)
	if err != nil {
		return nil, fmt.Errorf("encode billing row: %w", err)
	}
	row := make(map[string]json.RawMessage)
	if err := json.Unmarshal(raw, &row); err != nil {
		return nil, fmt.Errorf("decode billing row: %w", err)
	}
	if info, ok := directory[billing.OrganizationID]; ok {
		for key, value := range map[string]any{
			"name":                    info.Name,
			"slug":                    info.Slug,
			"organization_created_at": info.CreatedAt,
			"onboarding_completed_at": info.OnboardingCompletedAt,
		} {
			encoded, err := json.Marshal(value)
			if err != nil {
				return nil, fmt.Errorf("encode %s: %w", key, err)
			}
			row[key] = encoded
		}
	}
	return row, nil
}

// * ListAdminOrgsHandler returns all organizations with billing info, plus
// * (Phase 3, PULSE-90) each team's own name/slug/creation/onboarding — see
// * mergeAdminOrgDirectoryFields.
func ListAdminOrgsHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		orgs, err := db.ListOrganizationBilling(c.Request.Context())
		if err != nil {
			slog.Error("failed to list organization billing", "error", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to list organizations"})
			return
		}

		ids := make([]string, len(orgs))
		for i, o := range orgs {
			ids[i] = o.OrganizationID
		}
		// One extra query for the WHOLE list, never one per row (§7 Phase 3).
		// A failure here answers exactly like the billing read above — the
		// same database, and "half a list with names silently dropped" is not
		// an acceptable answer to a read failure any more than an empty list
		// would be.
		directory, err := db.GetOrganizationsByIDs(c.Request.Context(), ids)
		if err != nil {
			slog.Error("failed to read team directory", "error", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to list organizations"})
			return
		}

		// A nil slice, appended to, so an empty list still encodes as `null`
		// exactly as it did before Phase 3 (the billing read returns nil for
		// no rows); `make` here would have changed it to `[]`.
		// The limit each team is metered against, and the usage checker's last count of its current window
		// (admin_org_usage.go): one read for the whole list, never a count per team.
		usages := listAdminOrgUsages(c.Request.Context(), db, orgs, time.Now())

		var rows []map[string]json.RawMessage
		for i, o := range orgs {
			row, err := mergeAdminOrgDirectoryFields(o, directory)
			if err == nil {
				err = mergeAdminOrgUsage(row, usages[i])
			}
			if err != nil {
				slog.Error("failed to encode admin org list row", "error", err, "orgID", o.OrganizationID)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to list organizations"})
				return
			}
			rows = append(rows, row)
		}
		c.JSON(http.StatusOK, gin.H{"organizations": rows})
	}
}

// * GetAdminOrgHandler returns details for a single organization (billing +
// * sites), plus (Phase 3, PULSE-90) the same four top-level team fields as
// * ListAdminOrgsHandler — see mergeAdminOrgDirectoryFields's doc comment for
// * why an absent key and a present-but-null one mean different things.
func GetAdminOrgHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		orgID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}

		billing, err := db.GetOrganizationBilling(c.Request.Context(), orgID)
		if err != nil {
			slog.Error("failed to get organization billing", "error", err, "orgID", orgID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to get organization billing"})
			return
		}

		// * Orgs with no billing row (e.g. from sites only) get defaults so admin can view and grant plans.
		// * NextChargeOn is deliberately left at its zero value: an org with no
		// * billing row has no scheduled charge, and inventing "one month from now"
		// * would put a fabricated date on an operator's screen. Absent is honest.
		hasBillingRow := billing != nil
		if billing == nil {
			now := time.Now()
			billing = &database.OrganizationBilling{
				OrganizationID:        orgID,
				PlanID:                "free",
				PageviewLimit:         billingpkg.FreeEventLimit,
				SubscriptionStatus:    "",
				BillingCustomerID:     "",
				BillingSubscriptionID: "",
				BillingInterval:       "",
				BusinessName:          "",
				CreatedAt:             now,
				UpdatedAt:             now,
			}
		}

		sites, err := db.ListSitesByOrganizationID(c.Request.Context(), orgID)
		if err != nil {
			slog.Error("failed to list sites for org", "error", err, "orgID", orgID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to list sites"})
			return
		}

		// The entitled limit and the current window's count, at the top level beside `billing`: the billing row's own
		// `pageview_limit` is the stored column and is not what Pulse meters (admin_org_usage.go).
		var usageBilling *database.OrganizationBilling
		if hasBillingRow {
			usageBilling = billing
		}
		resp := gin.H{
			"billing": billing,
			"sites":   sites,
			"usage":   resolveAdminOrgUsage(c.Request.Context(), db, orgID, usageBilling, time.Now()),
		}
		// Which kind of change the pending fields hold: an upgrade waiting on its payment, or a downgrade waiting for the
		// renewal. Both write the same three fields, and Warden called every one an upgrade until 28-11-2026. Absent when
		// there is no pending change or the catalog cannot say (billingpkg.PendingChangeTiming).
		// The current plan is priced as ChangePlanHandler priced it: an accepted offer's team at its agreed renewal price.
		current, currentOK, perr := renewalPriceCents(c.Request.Context(), db, billing)
		if perr != nil {
			slog.Error("failed to read the agreed price", "error", perr, "orgID", orgID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to read the team's agreed price"})
			return
		}
		if timing := billingpkg.PendingChangeTimingAt(current, currentOK, billing.BillingInterval,
			billing.PendingPlanID, billing.PendingLimit, billing.PendingInterval); timing != "" {
			resp["pending_change_timing"] = timing
		}
		// How many sites the team may have (teamSiteLimit): its plan's, or an accepted offer's own (ruling D12).
		siteLimit, _, serr := teamSiteLimit(c.Request.Context(), db, billing)
		if serr != nil {
			slog.Error("failed to read the team's site limit", "error", serr, "orgID", orgID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to read the team's site limit"})
			return
		}
		resp["site_limit"] = siteLimit
		// Same rule as the list handler: a lookup that fails is a 500, never a
		// silent omission of the four fields it would have filled in.
		directory, err := db.GetOrganizationsByIDs(c.Request.Context(), []string{orgID})
		if err != nil {
			slog.Error("failed to read team directory", "error", err, "orgID", orgID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to read team directory"})
			return
		}
		if info, ok := directory[orgID]; ok {
			resp["name"] = info.Name
			resp["slug"] = info.Slug
			resp["organization_created_at"] = info.CreatedAt
			resp["onboarding_completed_at"] = info.OnboardingCompletedAt
		}
		c.JSON(http.StatusOK, resp)
	}
}

type GrantPlanRequest struct {
	PlanID          string `json:"plan_id" binding:"required"`
	BillingInterval string `json:"billing_interval" binding:"required"`
	PageviewLimit   int64  `json:"pageview_limit" binding:"required"`
	// PeriodEnd is the calendar date the grant runs to, INCLUSIVE, "YYYY-MM-DD".
	// It was a full RFC3339 instant until migration 141; an admin granting a plan
	// was therefore choosing a time-of-day they had no way to reason about, and the
	// value went straight into the column the renewal guard compared against.
	// A grant has no time-of-day, so it no longer accepts one.
	//
	// Since migration 142 it lands in grant_expires_on rather than next_charge_on.
	// The wire key stays `period_end` on purpose: renaming it would need an
	// expand/contract across two repos for an internal admin form, and unlike
	// `next_charge_on` the name was never WRONG — a grant does have a period end.
	// What was wrong was storing it in the column that means "money moves here".
	PeriodEnd billingpkg.ChargeDate `json:"period_end" binding:"required"`
}

// * GrantPlanHandler manually sets an organization's plan
func GrantPlanHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		orgID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}

		var req GrantPlanRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			BadRequest(c, "Invalid request body")
			return
		}

		// Resolved BEFORE the mutation, not after. The audit write below is
		// best-effort by design, so an actor that cannot be resolved would
		// otherwise produce a granted plan with no attributable author.
		actorID, ok := adminActor(c)
		if !ok {
			return
		}

		// * Validate PlanID
		if _, ok := AllowlistString(req.PlanID, "plan_id", AllowedBillingPlanID); !ok {
			BadRequest(c, "Invalid plan_id")
			return
		}

		// * Update plan
		if req.PeriodEnd.IsZero() {
			BadRequest(c, "period_end must be a calendar date, YYYY-MM-DD")
			return
		}

		// * Update plan
		if err := db.AdminGrantPlan(c.Request.Context(), orgID, req.PlanID, req.BillingInterval, req.PageviewLimit, req.PeriodEnd); err != nil {
			slog.Error("failed to grant plan", "error", err, "orgID", orgID, "planID", req.PlanID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to grant plan"})
			return
		}

		// * Audit log
		payload := map[string]interface{}{
			"plan_id":          req.PlanID,
			"billing_interval": req.BillingInterval,
			"pageview_limit":   req.PageviewLimit,
			"period_end":       req.PeriodEnd,
		}
		if err := db.InsertAuditLog(c.Request.Context(), orgID, &actorID, nil, "admin_plan_granted", "subscription", payload); err != nil {
			slog.Error("audit log write failed", "error", err, "action", "admin_plan_granted", "orgID", orgID)
		}

		c.JSON(http.StatusOK, gin.H{"status": "success"})
	}
}

// * AdminBroadcastNotificationHandler sends a system notification to one or more
// * organisations. If org_ids is empty the notification is sent to all active orgs.
// * Only system_announcement and system_maintenance types are permitted.
//
// Phase 5: this handler DELEGATES. It used to loop the orgs itself, producing
// one event per org through the chokepoint; iris now owns both halves of that
// — the fan-out AND the announcement record the content belongs to — behind a
// single POST /internal/v1/admin/broadcasts.
//
// 🔑 WARDEN STILL CALLS PULSE, and that is the decision, not an accident of
// history: pulse is the chokepoint that writes the per-org org_audit_log rows
// (#454), and an organization's own record of what was done to it cannot be
// written by a service that does not hold org_audit_log. What moved to iris is
// the fan-out and the content; what stayed is the attribution.
//
// The response shape is UNCHANGED — sent/total/recipients/failed, still 201
// whatever happened — because Warden's toast reads those four numbers and this
// change must be invisible to it.
//
// Through Dittofeed (13-11-2026, ruling: every Pulse email goes through
// it): when the broadcast's wave is released, the Iris call is stored as ONE
// routed send (database.SendSystemBroadcast, under database.SystemBroadcastUserID)
// and RoutedBroadcastSender makes it when the journey hands it back. The answer
// then carries the PLANNED numbers, counted with the audience preview's rules,
// and `routed: true`; everything Iris would refuse is refused before that.
func AdminBroadcastNotificationHandler(db *database.Client, irisClient *iris.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		var req struct {
			Type    string          `json:"type"`
			Payload json.RawMessage `json:"payload"`
			OrgIDs  []string        `json:"org_ids"` // empty = all orgs, unless user_ids names people
			// UserIDs addresses people DIRECTLY, beside the org fan-out, so
			// somebody who is not in a selected organisation can still be
			// reached. Optional; the org-only request is byte-identical to
			// what it was before this field existed.
			UserIDs []string `json:"user_ids"`
		}
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid body"})
			return
		}

		// Only allow system types.
		if req.Type != string(notifications.SystemAnnouncement) && req.Type != string(notifications.SystemMaintenance) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "broadcast only supports system_announcement and system_maintenance"})
			return
		}

		// Phase 5 (§10a #4): the operator id is no longer discarded — resolved
		// BEFORE any call, like every attributable admin write, so an
		// unattributable call cannot broadcast and leave no author.
		actorID, ok := adminActor(c)
		if !ok {
			return
		}

		// The producer-side payload check that used to run inside the
		// chokepoint, hoisted here because the chokepoint is no longer on this
		// path. It stays for the reason it always had: a malformed payload
		// caught HERE is a caller bug answered as a caller bug, before any
		// broadcast exists. Iris's own schema check remains the authority.
		typ := notifications.NotificationType(req.Type)
		if err := notifications.ValidatePayload(typ, req.Payload); err != nil {
			slog.Warn("broadcast: payload rejected", "type", req.Type, "error", err)
			c.JSON(http.StatusBadRequest, gin.H{"error": "payload does not match the schema for " + req.Type})
			return
		}

		// The content travels as DATA now (title/body/window), not as an opaque
		// payload blob: iris stores the announcement and renders from it.
		var kind, title, body string
		var startsAt, endsAt *time.Time
		switch typ {
		case notifications.SystemAnnouncement:
			var p notifications.SystemAnnouncementPayload
			if err := json.Unmarshal(req.Payload, &p); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid announcement payload"})
				return
			}
			kind, title, body = "announcement", p.Title, p.Body
		case notifications.SystemMaintenance:
			var p notifications.SystemMaintenancePayload
			if err := json.Unmarshal(req.Payload, &p); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid maintenance payload"})
				return
			}
			kind, title, body = "maintenance", p.Title, p.Body
			// Optional by design — the Warden composer collects no dates.
			startsAt, endsAt = p.StartsAt, p.EndsAt
		}

		// Everything Iris would refuse is refused HERE, on both paths. Routed,
		// the Iris call happens later with nobody waiting for its answer, and
		// iris.AdminBroadcast is never retried (each call mints a new
		// announcement), so this request is the operator's one chance to fix it.
		if reason := broadcastRefusal(title, body, startsAt, endsAt); reason != "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": reason})
			return
		}

		// The direct leg is resolved BEFORE anything is sent, for the reason
		// stated on iris.AdminBroadcastRequest.UserIDs: iris does not check
		// that a user_id belongs to a real person. It upserts whatever
		// recipient it is handed, so one mistyped character mints a ghost —
		// a receipt addressed to a uuid nobody will ever read, in a register
		// nobody owns. pulse holds the membership mirror, so pulse is where an
		// unknown id has to die.
		directUsers, orgsByUser, failedUsers, err := resolveDirectUsers(c.Request.Context(), db, req.UserIDs)
		if err != nil {
			slog.Error("broadcast: failed to resolve the targeted people", "error", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to resolve the targeted people"})
			return
		}

		orgIDs := req.OrgIDs
		// 🔴 "Empty org_ids means every active organization" now carries a
		// condition, and the condition reads the RAW request rather than what
		// survived validation. A request that named people is a TARGETED send:
		// expanding its empty org list would turn "send to 1 person" into
		// "send to the entire fleet". Reading the VALIDATED list here instead
		// would be worse still — the blast radius would then depend on whether
		// the operator's uuid happened to be a member, so a typo, and only a
		// typo, would broadcast to everyone.
		if len(orgIDs) == 0 && len(req.UserIDs) == 0 {
			orgIDs, err = db.ListActiveOrganizationIDs(c.Request.Context())
			if err != nil {
				slog.Error("failed to list active organizations for broadcast", "error", err)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list organizations"})
				return
			}
		}

		// `sent` counts ORGANISATIONS that got an event. `recipients` counts the
		// RECEIPTS those events fanned out to, and it is the number that says
		// whether a person will actually see this: an org whose member mirror is
		// unpopulated, or which has the `system` category disabled, resolves to
		// zero recipients with no error. Without it, "sent to 6 of 6
		// organizations" can still mean nobody was reached, and the caller
		// cannot tell.
		//
		// `failed` names the organisations that did not get one, so a partial
		// broadcast is diagnosable from the response instead of only from a
		// slog.Warn the console never sees.
		failed := make([]string, 0)
		valid := make([]string, 0, len(orgIDs))
		for _, orgID := range orgIDs {
			// A malformed org id fails HERE, deterministically, and never
			// reaches iris: the broadcast surface rejects the WHOLE request on
			// one unparseable id, so a single typo would cost every other org
			// its notification. The pinned contract is that a bad org lands in
			// `failed` while the good ones are delivered.
			//
			// ⚠️ The length check is load-bearing beside the parse. uuid.Parse
			// also accepts urn:uuid:, braced and bare-32-hex forms; iris's
			// isUUID accepts ONLY the 36-char hyphenated form. A non-canonical
			// id passing this filter would make iris reject the WHOLE request
			// as terminal — the exact one-typo-costs-every-org outcome this
			// loop exists to prevent.
			if _, err := uuid.Parse(orgID); err != nil || len(orgID) != 36 {
				failed = append(failed, orgID)
				slog.Warn("broadcast: org id is not a uuid", "org_id", orgID)
				continue
			}
			valid = append(valid, orgID)
		}

		sent, recipients := 0, 0
		// 🔑 A STRICT PASSTHROUGH of iris's own field, and false until iris
		// says otherwise. It reports what iris DID with the direct leg, so it
		// stays false when iris never answered at all: an outage is a
		// different failure with a different report — every requested org in
		// `failed`, and `recipients` at 0 against a non-zero `direct_people`.
		// Synthesising true there would put a claim about the direct event in
		// a field whose whole meaning is "iris processed the request and could
		// not create that ONE event", and the console could not tell the two
		// apart.
		usersLegFailed := false
		// Either leg on its own is a send. A people-only broadcast has no orgs
		// at all, and iris accepts customer with org_ids OR user_ids non-empty.
		if len(valid) > 0 || len(directUsers) > 0 {
			irisReq := iris.AdminBroadcastRequest{
				Kind:       kind,
				Title:      title,
				Body:       body,
				Audience:   "customer",
				OrgIDs:     valid,
				UserIDs:    directUsers,
				OperatorID: actorID,
				StartsAt:   startsAt,
				EndsAt:     endsAt,
			}
			// The audience is counted BEFORE anything is stored, with the
			// preview's own rules (database.CountBroadcastAudience), because a
			// routed answer can only report what the send WILL reach. A count
			// that fails refuses the request with nothing stored or sent:
			// answering "reached 0" instead would invite a second broadcast.
			audience, err := db.CountBroadcastAudience(c.Request.Context(),
				database.BroadcastOrgScope{IDs: valid}, directUsers)
			if err != nil {
				slog.Error("broadcast: failed to count the audience", "error", err)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to count the broadcast's audience"})
				return
			}
			// RouteSend true is "send now": the wave not released, the bypass,
			// no sender registered, or a store that failed. Then the direct
			// call below runs exactly as before.
			messageID := string(database.SendSystemBroadcast) + ":" + uuid.NewString()
			if stored, merr := json.Marshal(routedBroadcast{Type: req.Type, Request: irisReq, OrgsByUser: orgsByUser}); merr == nil &&
				!db.RouteSend(c.Request.Context(), database.SendSystemBroadcast, database.SystemBroadcastUserID, messageID, stored) {
				slog.Info("broadcast: routed through Dittofeed", "message_id", messageID, "type", req.Type,
					"orgs", len(valid), "people", len(directUsers), "actor_id", actorID)
				// The same keys with the same meanings, PLANNED: Warden's toast
				// reads them unchanged. `failed` holds what pulse refused here;
				// what Iris could not reach later is in the sender's log.
				c.JSON(http.StatusCreated, gin.H{
					"sent":             len(valid),
					"total":            len(orgIDs),
					"recipients":       audience.Recipients,
					"failed":           failed,
					"direct_people":    len(directUsers),
					"failed_users":     failedUsers,
					"users_leg_failed": false,
					"routed":           true,
				})
				return
			}
			resp, err := irisClient.AdminBroadcast(c.Request.Context(), &irisReq)
			if err != nil {
				// A TERMINAL refusal is a contract violation — the fix is in
				// the request, not in the estate's health. Folding it into
				// "reached 0 of N" would send the operator to check iris when
				// the real problem is, say, an over-long title. Surface iris's
				// own reason instead; Warden's toast renders the message.
				var apiErr *messaging.APIError
				if errors.As(err, &apiErr) && apiErr.Terminal() {
					slog.Error("broadcast: iris refused the call as terminal",
						"type", req.Type, "orgs", len(valid), "actor_id", actorID,
						"code", apiErr.Code(), "error", err)
					c.JSON(http.StatusBadGateway, gin.H{
						"error": "iris refused the broadcast: " + apiErr.Message(),
					})
					return
				}
				// An outage-shaped failure: one call, one verdict — nothing was
				// broadcast, so every org the caller asked for is failed. NOT
				// retried here — the surface is deliberately not idempotent
				// across calls, so an automatic second attempt could
				// double-send receipts. The operator sees the numbers and
				// decides.
				slog.Error("broadcast: iris was unreachable for the whole call",
					"type", req.Type, "orgs", len(valid), "actor_id", actorID, "error", err)
				failed = append(failed, valid...)
			} else {
				sent = len(resp.Orgs)
				recipients = resp.ReceiptsCreated
				usersLegFailed = resp.UsersLegFailed
				failed = append(failed, resp.FailedOrgIDs...)
				recordBroadcastAudit(c.Request.Context(), db, actorID, req.Type, resp, directUsers, orgsByUser)
			}
		}
		// Still 201. The status code is not the signal and never was — the
		// caller has to read the body either way, because a broadcast that
		// reaches 0 of 6 organisations is a fully-processed request that
		// achieved nothing. Warden fails its toast on the numbers.
		c.JSON(http.StatusCreated, gin.H{
			"sent":       sent,
			"total":      len(orgIDs),
			"recipients": recipients,
			"failed":     failed,
			// The direct leg's two additions. `direct_people` is what the
			// request ADDRESSED — validated and forwarded — not what iris
			// reached: `recipients` remains the only number that says whether
			// anybody will see this, and it counts both legs. `failed_users`
			// is always present, [] when clean, so the console never has to
			// tell an absent key from an empty one.
			"direct_people": len(directUsers),
			"failed_users":  failedUsers,
			// ⚠️ `users_leg_failed` is NOT a third bucket of refused ids and
			// the people behind it must never be folded into `failed_users`,
			// which means "pulse refused this id": they are members, pulse
			// forwarded them, and iris could not create their event. Reporting
			// them as refused would tell the console these people do not
			// exist. Always present, false when clean, so the console never
			// has to read an absent key as a healthy one.
			"users_leg_failed": usersLegFailed,
			// Always present, like users_leg_failed: false here, true on the
			// routed answer, whose numbers are planned rather than reached.
			"routed": false,
		})
	}
}

// Iris's composer limits (iris internal/api/broadcasts.go, validateBroadcast), counted the way Iris counts them: in
// runes, after trimming.
const (
	broadcastTitleMax = 200
	broadcastBodyMax  = 4000
)

// broadcastRefusal answers what Iris would refuse in a broadcast's content, "" when nothing. The operator id is
// checked by adminActor and the audience by the handler, so these are the rest of Iris's terminal refusals.
func broadcastRefusal(title, body string, startsAt, endsAt *time.Time) string {
	title, body = strings.TrimSpace(title), strings.TrimSpace(body)
	switch {
	case title == "":
		return "title is required"
	case utf8.RuneCountInString(title) > broadcastTitleMax:
		return fmt.Sprintf("title is longer than %d characters", broadcastTitleMax)
	case body == "":
		return "body is required"
	case utf8.RuneCountInString(body) > broadcastBodyMax:
		return fmt.Sprintf("body is longer than %d characters", broadcastBodyMax)
	case startsAt != nil && endsAt != nil && !endsAt.After(*startsAt):
		return "ends_at must be after starts_at"
	}
	return ""
}

// routedBroadcast is what a routed broadcast stores (dittofeed_messages.request): the Iris request exactly as the
// handler built it, and what the audit rows need. No address: Iris resolves the people from the ids.
type routedBroadcast struct {
	Type       string                     `json:"type"`
	Request    iris.AdminBroadcastRequest `json:"request"`
	OrgsByUser map[string][]string        `json:"orgs_by_user,omitempty"`
}

// broadcastAuditor writes an organisation's audit rows (*database.Client).
type broadcastAuditor interface {
	InsertAuditLog(ctx context.Context, orgID string, actorID *string, actorEmail *string, action, resourceType string, payload interface{}) error
}

// adminBroadcaster is Iris's admin broadcast (*iris.Client).
type adminBroadcaster interface {
	AdminBroadcast(ctx context.Context, req *iris.AdminBroadcastRequest) (*iris.AdminBroadcastResponse, error)
}

// recordBroadcastAudit writes the record of a broadcast Iris answered. The direct path and RoutedBroadcastSender both
// call it, so a routed broadcast leaves the same rows.
func recordBroadcastAudit(ctx context.Context, db broadcastAuditor, actorID, typ string, resp *iris.AdminBroadcastResponse, directUsers []string, orgsByUser map[string][]string) {
	for _, org := range resp.Orgs {
		// Each REACHED org gets its OWN audit row — org_audit_log
		// is the organization's record of what was done to it, and
		// a broadcast is done to every org it reaches. The count is
		// now that org's own receipts, not the whole broadcast's
		// sum: iris reports per-org numbers, so the row can finally
		// say how many people THIS org's copy reached.
		//
		// Best-effort by the same rule as every audit write here:
		// the broadcast already happened; a failed audit insert is
		// logged, never unwound.
		if err := db.InsertAuditLog(ctx, org.OrgID, &actorID, nil,
			"org.broadcast_sent", "notification", map[string]any{
				"type": typ, "recipients": org.ReceiptsCreated,
				"announcement_id": resp.AnnouncementID,
			}); err != nil {
			slog.Error("broadcast: audit insert failed", "org_id", org.OrgID, "error", err, "component", "admin_audit")
		}
	}
	// The direct leg's audit, written per (person, organisation):
	// org_audit_log is the organization's record of what was done
	// to it, and one of its people being notified is something
	// done to it. A person in two orgs is recorded in both — the
	// same fan-out their receipts have.
	//
	// 🔴 Skipped entirely when iris reports the users leg failed.
	// No event was created, so a row saying somebody was notified
	// would record something that did not happen — the same rule
	// the org loop above follows by iterating only REACHED orgs.
	if !resp.UsersLegFailed {
		for _, userID := range directUsers {
			for _, orgID := range orgsByUser[userID] {
				if err := db.InsertAuditLog(ctx, orgID, &actorID, nil,
					"org.user_notified", "notification", map[string]any{
						"user_id":         userID,
						"announcement_id": resp.AnnouncementID,
						"type":            typ,
					}); err != nil {
					slog.Error("broadcast: direct-recipient audit insert failed",
						"org_id", orgID, "user_id", userID, "error", err, "component", "admin_audit")
				}
			}
		}
	} else {
		// ⚠️ THE RESPONSE CANNOT SAY THIS. `failed_users` is
		// defined as the ids pulse refused (malformed or unknown),
		// so putting a leg failure in it would tell the console
		// "these people are not members" about people who are.
		// What the caller sees instead is `recipients`, which
		// carries both legs and is short by this one — and this
		// log line, which names the announcement.
		slog.Error("broadcast: iris could not create the direct-recipients event",
			"announcement_id", resp.AnnouncementID, "people", len(directUsers))
	}
	if len(resp.FailedOrgIDs) > 0 {
		slog.Warn("broadcast: iris could not reach every organisation",
			"announcement_id", resp.AnnouncementID, "failed", len(resp.FailedOrgIDs))
	}
}

// RoutedBroadcastSender is the routed sender for a Warden broadcast, registered at boot: the one Iris call the handler
// used to make, when Dittofeed (or the safety net) hands the broadcast back, then the same audit rows. Never retried:
// the delivery claim runs it at most once, and a second AdminBroadcast would be a second announcement. A failure is
// logged with the message id and counted by the routed path's `failed` outcome.
func RoutedBroadcastSender(db broadcastAuditor, ic adminBroadcaster) database.RoutedSender {
	return func(ctx context.Context, m *database.DittofeedMessage) error {
		var b routedBroadcast
		if err := json.Unmarshal(m.Request, &b); err != nil {
			return fmt.Errorf("routed broadcast %s: decode request: %w", m.MessageID, err)
		}
		resp, err := ic.AdminBroadcast(ctx, &b.Request)
		if err != nil {
			slog.Error("routed broadcast: iris did not take it; not retried", "message_id", m.MessageID,
				"type", b.Type, "orgs", len(b.Request.OrgIDs), "people", len(b.Request.UserIDs), "error", err)
			return fmt.Errorf("routed broadcast %s: %w", m.MessageID, err)
		}
		slog.Info("routed broadcast: sent", "message_id", m.MessageID, "announcement_id", resp.AnnouncementID,
			"orgs", len(resp.Orgs), "receipts", resp.ReceiptsCreated)
		recordBroadcastAudit(ctx, db, b.Request.OperatorID, b.Type, resp, b.Request.UserIDs, b.OrgsByUser)
		return nil
	}
}

// resolveDirectUsers splits the requested user_ids into the people a broadcast
// may address and the ids it must refuse, and returns each addressable
// person's organizations for the audit fan-out.
//
// 🔑 A malformed id and an unknown id are the SAME answer to the caller. The
// console shows an excluded row either way, and the difference between "you
// mistyped this" and "this person belongs to no organization" is not one the
// response has to make — while making it would tell an outside caller whether
// a given uuid is a real user, one probe at a time.
//
// Duplicates are collapsed first, FIRST OCCURRENCE WINS — the rule iris
// applies to the recipients it is handed, applied here too so the two agree.
// Without it one notification would take two audit rows in every org the
// duplicated person belongs to.
//
// It writes nothing, which is what lets the preview handler run the identical
// validation: a preview that could disagree with the send would be believed.
func resolveDirectUsers(ctx context.Context, db *database.Client, ids []string) (valid []string, orgsByUser map[string][]string, failed []string, err error) {
	valid, failed = make([]string, 0, len(ids)), make([]string, 0)
	orgsByUser = map[string][]string{}
	if len(ids) == 0 {
		return valid, orgsByUser, failed, nil
	}

	type candidate struct {
		id         string
		wellFormed bool
	}
	ordered := make([]candidate, 0, len(ids))
	lookup := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		// ⚠️ The length check is load-bearing beside the parse, for the same
		// reason it is on the org loop: uuid.Parse also accepts urn:uuid:,
		// braced and bare-32-hex forms, and iris's isUUID accepts ONLY the
		// 36-char hyphenated one. A non-canonical id forwarded from here would
		// make iris reject the WHOLE request as terminal — one typo costing
		// every organisation AND every other person their notification.
		wellFormed := len(id) == 36
		if _, perr := uuid.Parse(id); perr != nil {
			wellFormed = false
		}
		ordered = append(ordered, candidate{id: id, wellFormed: wellFormed})
		if wellFormed {
			lookup = append(lookup, id)
		}
	}

	orgsByUser, err = db.ListOrgIDsForUsers(ctx, lookup)
	if err != nil {
		return nil, nil, nil, err
	}

	// Request order is preserved across both classes, so the console's rows
	// come back in the order the operator entered them.
	for _, cand := range ordered {
		if !cand.wellFormed || len(orgsByUser[cand.id]) == 0 {
			failed = append(failed, cand.id)
			continue
		}
		valid = append(valid, cand.id)
	}
	return valid, orgsByUser, failed, nil
}

// ── operator-relayed admin surface ───────────────────────────────────────────
//
// These handlers are reached ONLY under /internal/admin, gated by
// InternalAuthMiddleware, so Warden can drive them without holding a user
// session. They were mounted there in P2 while /api/admin was still live —
// deliberately, rather than teaching that group a second credential — and P3
// then deleted /api/admin (27-08-2026), which is why P3 was a deletion and not
// a migration.
//
// 🔑 On that surface there is no authenticated user, so the actor for pulse's
// own org_audit_log arrives in a header. That is the SAME trust model
// ciphera-id already uses for POST /internal/audit: the caller is trusted
// because it holds INTERNAL_SECRET, and the identity it relays is taken at its
// word. Warden's own log is the authoritative record — it carries actor_type,
// step-up state and a two-row attempted/terminal pair that this one cannot.

// OperatorIDHeader carries the Ciphera ID `sub` of the human on whose behalf an
// internal admin call is being made.
const OperatorIDHeader = "X-Operator-Id"

// adminActor resolves who to attribute a write to.
//
// On /internal/admin there is no session, so the relayed header is required and
// must be a UUID — org_audit_log.actor_id is a UUID column, and a malformed
// value would fail the insert AFTER the mutation had already happened.
// Refusing up front is the difference between "nothing happened" and "it
// happened and nobody knows who did it".
//
// ⚠️ DO NOT DELETE the session-user branch below as "dead code". It is
// unreachable TODAY — since P3 removed /api/admin (27-08-2026) the only mount
// of the only caller is POST /internal/admin/orgs/:id/grant-plan, whose sole
// middleware is InternalAuthMiddleware, and nothing on that chain sets
// "userID". But the branch is not a leftover: it is the precedence rule that an
// authenticated actor beats a CALLER-SUPPLIED X-Operator-Id. Remove it and the
// moment any caller is remounted behind AuthMiddleware, a logged-in user can
// attribute their own writes to somebody else by setting a header. That is a
// nil check being deleted because no caller currently passes nil.
// TestAdminActor_AuthenticatedUserBeatsTheRelayedHeader pins it.
func adminActor(c *gin.Context) (string, bool) {
	if uid := c.GetString("userID"); uid != "" {
		return uid, true
	}
	relayed := strings.TrimSpace(c.GetHeader(OperatorIDHeader))
	if relayed == "" {
		BadRequest(c, OperatorIDHeader+" is required on the internal admin surface")
		return "", false
	}
	if _, err := uuid.Parse(relayed); err != nil {
		BadRequest(c, OperatorIDHeader+" must be a valid UUID")
		return "", false
	}
	return relayed, true
}

// AdminOrgMembersHandler lists an organization's members.
//
// ⚠️ Returns ids and roles, never names or emails: pulse does not store them
// and ciphera-id is zero-knowledge. See database.OrgMember.
func AdminOrgMembersHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		orgID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		members, err := db.ListOrgMembers(c.Request.Context(), orgID)
		if err != nil {
			slog.Error("failed to list org members", "error", err, "orgID", orgID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to list members"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"members": members, "total": len(members)})
	}
}

// AdminMembershipsHandler returns every team membership in one read (OPS-16):
// Warden's people list shows each account's teams, and since PULSE-94 those
// live only in Pulse. Ids, team names and role slugs only, never a person's
// name or email (Pulse holds neither). A read failure is a 500, never an empty
// list, so Warden can say "could not load" instead of "belongs to nothing".
func AdminMembershipsHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		memberships, err := db.ListAllMemberships(c.Request.Context())
		if err != nil {
			slog.Error("failed to list memberships", "error", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to list memberships"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"memberships": memberships, "total": len(memberships)})
	}
}

// AdminOrgAuditHandler returns an organization's own audit log — pulse's
// org-scoped record, which is a different log from Warden's operator record and
// is shown alongside it rather than merged with it.
func AdminOrgAuditHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		orgID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		limit := parseIntParam(c.Query("limit"), 20, 1, 200)
		offset := parseIntParam(c.Query("offset"), 0, 0, 0)

		entries, total, err := db.ListAuditLog(c.Request.Context(), orgID, limit, offset, nil)
		if err != nil {
			slog.Error("failed to list org audit log", "error", err, "orgID", orgID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to list audit log"})
			return
		}
		c.JSON(http.StatusOK, gin.H{"entries": entries, "total": total})
	}
}

// AdminBroadcastAudienceHandler counts what a broadcast WOULD reach, without
// sending it.
//
// 🔴 It applies the same "empty org_ids means every active organization" rule as
// the send handler, deliberately: a preview that could disagree with the send
// is worse than no preview, because it would be believed. That rule now carries
// the send's condition too — naming people makes the send targeted, so a
// preview that named people and no orgs must not count the whole fleet.
//
// It WRITES NOTHING. The people half runs the send's own resolveDirectUsers,
// so "unknown" means here exactly what it will mean at send time.
//
// 🔑 The counts span BOTH legs. `recipients` is every notification the send
// would write — one per member per selected organization, plus one per person
// named directly — and `people` is the distinct humans behind them, so
// somebody who is both a member and named is one person receiving two.
func AdminBroadcastAudienceHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		var req struct {
			OrgIDs  []string `json:"org_ids"`
			UserIDs []string `json:"user_ids"`
		}
		// A GET-shaped question with a POST body: the org list can be long, and
		// an empty body is the common case (everyone).
		if c.Request.ContentLength > 0 {
			if err := c.ShouldBindJSON(&req); err != nil {
				BadRequest(c, "invalid body")
				return
			}
		}
		for _, id := range req.OrgIDs {
			if _, err := uuid.Parse(id); err != nil {
				BadRequest(c, "org_ids must all be UUIDs")
				return
			}
		}
		// ⚠️ A malformed USER id is NOT a 400 here, where a malformed org id
		// is. The asymmetry is the point: an unknown person is a row the
		// console has to show the operator and let them fix, so it is reported
		// as data (unknown_users) rather than refusing the whole preview and
		// leaving the composer with no counts at all.
		directPeople, _, unknownUsers, err := resolveDirectUsers(c.Request.Context(), db, req.UserIDs)
		if err != nil {
			slog.Error("failed to resolve the targeted people", "error", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to count audience"})
			return
		}

		// The org leg's scope is the send's expansion rule read back: org_ids
		// empty means every active organization ONLY when nobody was named
		// directly. A people-only preview has NO org leg, which is a different
		// answer from "everyone" and is why the scope is a named value rather
		// than an empty slice.
		scope := database.BroadcastOrgScope{
			All: len(req.OrgIDs) == 0 && len(req.UserIDs) == 0,
			IDs: req.OrgIDs,
		}
		// ONE query for both legs, counted together — see
		// database.CountBroadcastAudience for why they cannot be counted apart
		// and added up afterwards.
		audience, err := db.CountBroadcastAudience(c.Request.Context(), scope, directPeople)
		if err != nil {
			slog.Error("failed to count broadcast audience", "error", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to count audience"})
			return
		}
		c.JSON(http.StatusOK, broadcastAudienceResponse{
			BroadcastAudience: audience,
			DirectPeople:      len(directPeople),
			UnknownUsers:      unknownUsers,
		})
	}
}

// broadcastAudienceResponse is the preview's wire shape: the org-side counts
// EMBEDDED rather than re-listed, so the three keys the console already reads
// (organizations/recipients/people) cannot drift from database.BroadcastAudience
// while a fourth is added beside them.
type broadcastAudienceResponse struct {
	database.BroadcastAudience
	// DirectPeople counts the people the send ADDRESSES directly. It is a
	// breakdown of the audience, not a number to add to it: People already
	// counts these humans, once each, whether or not a selected organization
	// also contains them, and Recipients already carries the extra
	// notification each of them receives.
	//
	// 🔑 It is reported separately because it is the only key that says how
	// much of the audience came from the operator's own list. Adding it to
	// People would count somebody who is both a member and a named person
	// twice, and the composer would promise more humans than exist.
	DirectPeople int `json:"direct_people"`
	// UnknownUsers are the ids the send would refuse: malformed, or belonging
	// to no organization. Always present, [] when clean.
	UnknownUsers []string `json:"unknown_users"`
}

// AdminRefundRequest is an operator-initiated refund against a specific payment.
type AdminRefundRequest struct {
	// PaymentID is REQUIRED and is not defaulted to the org's last payment.
	//
	// 🔴 An operator refunding "the last payment" is refunding whatever landed
	// most recently, which on a renewal boundary is not the charge they were
	// looking at. Naming the payment makes the request say what it means, and
	// makes a stale screen fail loudly instead of refunding the wrong charge.
	PaymentID string `json:"payment_id" binding:"required"`
	// AmountCents is the amount to refund, in cents. Must be positive.
	AmountCents int64 `json:"amount_cents" binding:"required"`
	// Reason is recorded on the audit row and sent to Mollie as the description.
	Reason string `json:"reason"`
}

// AdminRefundPaymentHandler refunds a payment on an operator's behalf.
//
// 🔴 IT REFUNDS AT MOLLIE AND DOES NOT WRITE THE CREDIT NOTE. Mollie's refund
// webhook does that, through the same per-refund path as a refund somebody made
// by hand in the Mollie dashboard. Booking it here as well would mean two
// writers for one economic object and two chances to disagree; the webhook is
// the one that also has to handle the dashboard case, so it is the one that
// keeps the job.
//
// ⚠️ WHAT THAT COSTS, STATED: the credit note appears a moment later, not
// instantly, so a UI must not read "no credit note yet" as "the refund failed".
// The refund id is returned here precisely so a caller can say "issued, booking".
func AdminRefundPaymentHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		orgID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}

		var req AdminRefundRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			BadRequest(c, "Invalid request body")
			return
		}
		req.PaymentID = strings.TrimSpace(req.PaymentID)
		if req.PaymentID == "" {
			BadRequest(c, "payment_id is required")
			return
		}
		if req.AmountCents <= 0 {
			BadRequest(c, "amount_cents must be a positive number of cents")
			return
		}

		// Resolved BEFORE the money moves, exactly as GrantPlanHandler does: the
		// audit write is best-effort, so an unresolvable actor must not be able
		// to move money and leave no author.
		actorID, ok := adminActor(c)
		if !ok {
			return
		}

		// 🔴 THE PAYMENT MUST BELONG TO THIS ORGANIZATION.
		//
		// Without this, a caller who knows any Mollie payment id could refund
		// another tenant's charge through this org's URL. The invoice mirror is
		// the local record of which org a payment was booked against, so it is
		// the authority for that question — not the caller's path parameter.
		inv, err := db.GetInvoiceMirrorByPaymentID(c.Request.Context(), req.PaymentID)
		if err != nil {
			slog.Error("admin refund: invoice lookup failed", "error", err, "orgID", orgID, "paymentID", req.PaymentID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to look up the payment"})
			return
		}
		if inv == nil || inv.OrgID != orgID {
			// One answer for "no such payment" and "not yours", so this cannot be
			// used to discover which payment ids exist.
			c.JSON(http.StatusNotFound, gin.H{"error": "No such payment for this organization"})
			return
		}
		if inv.DocumentType == "credit_note" {
			BadRequest(c, "That is a credit note, not a payment")
			return
		}

		// Refunding more than was charged is refused HERE rather than left to
		// Mollie, so the refusal names the actual numbers.
		alreadyCredited, err := db.SumCreditNotesForPayment(c.Request.Context(), req.PaymentID)
		if err != nil {
			slog.Error("admin refund: could not total prior credit notes", "error", err, "paymentID", req.PaymentID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to check prior refunds"})
			return
		}

		// 🔴 THE HALF THAT USED TO BE MISSING. A credit note only exists once
		// Mollie SETTLES a refund, so for the whole pending window the sum above
		// is zero and this endpoint would happily issue a second refund for the
		// full charge. Measured on production 01-09-2026, ninety seconds after
		// the estate's first Warden refund: `refundable_cents` still read 847 on
		// a payment whose Mollie `amountRemaining` was already 0.00. Only Mollie
		// stopped it, as a 502 that reads like an outage rather than "you
		// already refunded this".
		inFlight, err := db.SumInFlightRefundsForPayment(c.Request.Context(), req.PaymentID)
		if err != nil {
			slog.Error("admin refund: could not total in-flight refunds", "error", err, "paymentID", req.PaymentID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to check refunds already in flight"})
			return
		}
		remaining := int64(inv.TotalCents) - alreadyCredited - inFlight
		if req.AmountCents > remaining {
			c.JSON(http.StatusConflict, gin.H{
				"error": fmt.Sprintf(
					"That is more than remains on this payment: charged %d, already refunded %d, %d issued and not yet settled, %d left.",
					inv.TotalCents, alreadyCredited, inFlight, remaining),
				"code": "refund_exceeds_remaining",
			})
			return
		}

		// ── The provider's own answer, as a second opinion ──────────────────
		//
		// 🔑 THIS CATCHES WHAT NO LOCAL RECORD CAN: a refund issued in the Mollie
		// DASHBOARD, which pulse never saw. `maybeHandleRefundIn` exists because
		// that happens, so the local sums above can be complete and still be
		// wrong about what Mollie will allow.
		//
		// ⚠️ FAILS OPEN, deliberately. If Mollie cannot be read, or stops sending
		// `amountRemaining`, this must not become an outage on the refund path:
		// the local guard above still holds, and Mollie itself still refuses
		// anything it cannot cover. Losing a second opinion is not worth losing
		// the ability to refund.
		if mp, perr := billingpkg.GlobalMollieClient().GetPayment(c.Request.Context(), req.PaymentID); perr != nil {
			slog.Warn("admin refund: could not read Mollie's remaining amount, proceeding on local state",
				"error", perr, "paymentID", req.PaymentID)
		} else if mp != nil && mp.AmountRemaining != nil {
			providerRemaining, aerr := parseMollieAmount(mp.AmountRemaining)
			if aerr != nil {
				slog.Warn("admin refund: Mollie sent an unparseable amountRemaining, proceeding on local state",
					"error", aerr, "paymentID", req.PaymentID)
			} else if req.AmountCents > providerRemaining {
				c.JSON(http.StatusConflict, gin.H{
					"error": fmt.Sprintf(
						"Mollie has only %d left on this payment, not %d. Something has already been refunded that pulse has not recorded — check the Mollie dashboard before retrying.",
						providerRemaining, req.AmountCents),
					"code": "refund_exceeds_provider_remaining",
				})
				return
			}
		}

		description := strings.TrimSpace(req.Reason)
		if description == "" {
			description = "Refund"
		}

		refundID, err := billingpkg.GlobalMollieClient().RefundPayment(
			c.Request.Context(), req.PaymentID, req.AmountCents, description)
		if err != nil {
			slog.Error("admin refund: mollie refused", "error", err, "orgID", orgID, "paymentID", req.PaymentID)
			// The audit row records the ATTEMPT that failed, so a refund that was
			// tried and refused is not invisible.
			_ = db.InsertAuditLog(c.Request.Context(), orgID, &actorID, nil, "admin_refund_failed", "billing",
				map[string]interface{}{"payment_id": req.PaymentID, "amount_cents": req.AmountCents, "error": err.Error()})
			c.JSON(http.StatusBadGateway, gin.H{"error": "Mollie refused the refund. Nothing was refunded."})
			return
		}

		// 🔴 MONEY HAS MOVED BY THIS LINE. Everything below is recording, and none
		// of it may return an error to the caller that reads as "the refund did
		// not happen" — it did.

		// Record the refund BEFORE the audit row, because this one is load-bearing
		// for correctness rather than for history: until it exists, this payment
		// still looks fully refundable to the next operator and to the Refund
		// button. It is written on Mollie's refund id, so a retry cannot
		// double-count it.
		//
		// ⚠️ A failure here is logged at ERROR and does NOT fail the request. The
		// refund happened; telling the caller otherwise would be the worse lie.
		// The cost of losing this row is a re-opened double-refund window, which
		// Mollie's own refusal still backstops — so it is loud, not fatal.
		if err := db.InsertRefundIntent(c.Request.Context(), database.RefundIntent{
			RefundID:        refundID,
			OrgID:           orgID,
			SourcePaymentID: req.PaymentID,
			AmountCents:     req.AmountCents,
			Currency:        inv.Currency,
			Reason:          description,
		}, &actorID); err != nil {
			slog.Error("🔴 admin refund: ISSUED but the in-flight record failed — this payment will look refundable again",
				"error", err, "orgID", orgID, "paymentID", req.PaymentID, "refundID", refundID)
		}

		if err := db.InsertAuditLog(c.Request.Context(), orgID, &actorID, nil, "admin_refund_issued", "billing",
			map[string]interface{}{
				"payment_id":   req.PaymentID,
				"refund_id":    refundID,
				"amount_cents": req.AmountCents,
				"reason":       description,
			}); err != nil {
			slog.Error("🔴 admin refund: ISSUED but the audit row failed",
				"error", err, "orgID", orgID, "paymentID", req.PaymentID, "refundID", refundID)
		}
		slog.Warn("admin refund issued", "orgID", orgID, "paymentID", req.PaymentID,
			"refundID", refundID, "amountCents", req.AmountCents, "actor", actorID)

		c.JSON(http.StatusOK, gin.H{
			"status":       "issued",
			"refund_id":    refundID,
			"amount_cents": req.AmountCents,
			// Said explicitly so a client does not treat the absent credit note as
			// a failure: the webhook books it, moments later.
			"credit_note": "pending",
		})
	}
}

// AdminInvoiceRow is one payment or credit note, as an OPERATOR needs it.
//
// 🔴 A SEPARATE TYPE FROM database.InvoiceMirror, for the same reason
// CustomerQuarantinedEvent is separate from the row it renders: serialising the
// stored row is how fields get published by accident. That row carries Odoo
// bookkeeping (sync status, attempt counts, last error, the PDF key) and a
// per-invoice billing email — none of which an operator needs to answer "was
// this customer charged twice", and all of which a struct would grow into
// silently.
type AdminInvoiceRow struct {
	ProviderPaymentID string    `json:"provider_payment_id"`
	InvoiceNumber     *string   `json:"invoice_number"`
	DocumentType      string    `json:"document_type"` // invoice | credit_note
	Status            string    `json:"status"`
	TotalCents        int       `json:"total_cents"`
	Currency          string    `json:"currency"`
	CreatedAt         time.Time `json:"created_at"`
	// SourcePaymentID is set on a CREDIT NOTE: the payment it reverses.
	// Empty on invoices, and empty on legacy credit notes whose key shape could
	// not be resolved — which means "cannot be linked", never "linked to nothing".
	SourcePaymentID string `json:"source_payment_id,omitempty"`
	// RefundableCents is what remains on this payment after every credit note
	// already booked against it. Zero on a credit note, and zero on a fully
	// refunded payment.
	//
	// 🔑 Computed here rather than in the UI, so the button that offers a refund
	// and the endpoint that performs one are working from the same arithmetic.
	// A UI that subtracted for itself would eventually disagree, and the
	// disagreement would surface as a refused refund the operator cannot explain.
	RefundableCents int64 `json:"refundable_cents"`
	// InFlightRefundCents is what has been issued against this payment and not
	// yet settled by Mollie. Already subtracted from RefundableCents — it is
	// reported separately so the UI can explain WHY the remainder shrank, rather
	// than showing a Refund button that silently vanished.
	InFlightRefundCents int64 `json:"in_flight_refund_cents,omitempty"`
}

// AdminOrgInvoicesHandler lists an organization's payments and credit notes.
//
// This is the read that "I was charged twice" actually needs: the question is
// about a LIST, and `organization_billing` holds exactly one payment id, so no
// arrangement of the billing row could ever answer it. Until this existed the
// answer came from psql.
func AdminOrgInvoicesHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		orgID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}

		mirrors, err := db.GetInvoiceMirrors(c.Request.Context(), orgID)
		if err != nil {
			slog.Error("failed to list invoice mirrors", "error", err, "orgID", orgID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to list invoices"})
			return
		}

		// Credit notes are summed per source payment in ONE pass here rather than
		// with a query per row: an org with fifty invoices would otherwise issue
		// fifty extra round trips to render one page.
		creditedBy := map[string]int64{}
		for _, m := range mirrors {
			if m.DocumentType == "credit_note" && m.SourcePaymentID != "" {
				creditedBy[m.SourcePaymentID] += int64(-m.TotalCents)
			}
		}

		// 🔴 REFUNDS ALREADY ON THEIR WAY OUT. A credit note only appears once
		// Mollie settles, so without this the list reports the FULL charge as
		// refundable for the whole pending window — and the Refund button stays
		// on a payment with nothing left. Measured on production 01-09-2026:
		// `refundable_cents = 847` ninety seconds after that exact amount had
		// been refunded.
		//
		// One query for the org, folded into the same per-payment map, so this
		// costs one round trip rather than one per row.
		inFlight, err := db.ListInFlightRefunds(c.Request.Context(), orgID)
		if err != nil {
			// 🔴 REFUSE rather than under-report. Rendering the list without this
			// is what put a live Refund button on a fully refunded payment, so a
			// failure here must not silently reproduce the defect it fixes.
			slog.Error("failed to list in-flight refunds", "error", err, "orgID", orgID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to list invoices"})
			return
		}
		inFlightBy := map[string]int64{}
		for _, r := range inFlight {
			inFlightBy[r.SourcePaymentID] += r.AmountCents
		}

		rows := make([]AdminInvoiceRow, 0, len(mirrors))
		for _, m := range mirrors {
			row := AdminInvoiceRow{
				ProviderPaymentID: m.ProviderPaymentID,
				InvoiceNumber:     m.InvoiceNumber,
				DocumentType:      m.DocumentType,
				Status:            m.Status,
				TotalCents:        m.TotalCents,
				Currency:          m.Currency,
				CreatedAt:         m.CreatedAt,
				SourcePaymentID:   m.SourcePaymentID,
			}
			if m.DocumentType != "credit_note" {
				// ⚠️ Clamped at zero. A payment credited beyond its own total is a
				// bookkeeping problem to investigate, not a negative refundable
				// amount to offer back — and a negative here would render as a
				// refund the operator could not make.
				remaining := int64(m.TotalCents) - creditedBy[m.ProviderPaymentID] - inFlightBy[m.ProviderPaymentID]
				if remaining > 0 {
					row.RefundableCents = remaining
				}
				// Reported separately from the arithmetic so the UI can SAY that
				// a refund is in flight, rather than leaving the operator to infer
				// it from a button that quietly disappeared.
				row.InFlightRefundCents = inFlightBy[m.ProviderPaymentID]
			}
			rows = append(rows, row)
		}

		c.JSON(http.StatusOK, gin.H{"invoices": rows, "in_flight_refunds": inFlight})
	}
}
