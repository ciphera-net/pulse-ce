package api

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"

	"github.com/ciphera/pulse-backend/internal/alerts"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/dataimport"
	"github.com/ciphera/pulse-backend/internal/edition"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// decodeEraseConfirmedOrgIDs reads POST /internal/users/:user_id/erase's
// OPTIONAL body and reports whether confirmed_organization_ids was NAMED at
// all, and if so, what it named.
//
// 🔴 A `*[]string` STRUCT FIELD CANNOT TELL THIS APART (PULSE-91, a review
// finding fixed before this shipped). encoding/json sets a pointer field to
// nil both when its key is ABSENT and when it is present with an explicit
// JSON `null` — decoding straight into a struct made
// {"confirmed_organization_ids": null} indistinguishable from no key at all,
// which took the legacy no-check path below and could erase a person who
// still solely owns a team. Decoding into map[string]json.RawMessage first
// (the technique mcp_capture.go's captureRegistration and
// notifications_preferences.go's GetPrefsHandler already use) answers "is
// the key here" before anything asks what it holds.
//
// Three outcomes for `present`:
//   - the key is ABSENT, or there is no body at all: present=false — the
//     legacy path, byte-identical to before confirmed_organization_ids
//     existed.
//   - the key is present with `null`: present=true, confirmed=[]string{} — a
//     real Phase 4 agreement that names no teams. eraseBlockersAgreed
//     already treats an empty confirmed list as "agrees to nothing", so this
//     still 409s when the account solely owns a team, exactly like an
//     explicit `[]` does.
//   - the key is present with a list: present=true, confirmed=that list.
//
// ok=false means the response has already been written: a body that is not
// a JSON object, or a confirmed_organization_ids that is neither `null` nor
// an array of strings, is a 400. The message is shared with the no-body path
// on purpose and names neither "organization" nor "workspace" — the PULSE-69
// wording guard (organization_wording_guard_test.go) scans this whole
// package, and "invalid request body" said what a bad body has always said
// here.
func decodeEraseConfirmedOrgIDs(c *gin.Context) (confirmed []string, present bool, ok bool) {
	raw, err := io.ReadAll(c.Request.Body)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
		return nil, false, false
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		// No body at all — every legacy caller and every pre-Phase-4 test
		// send exactly this.
		return nil, false, true
	}

	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		// Not a JSON object at all — an array, a scalar, or invalid JSON.
		// Worth refusing rather than silently taking the legacy path.
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
		return nil, false, false
	}

	rawIDs, hasKey := doc["confirmed_organization_ids"]
	if !hasKey {
		return nil, false, true
	}
	if bytes.Equal(bytes.TrimSpace(rawIDs), []byte("null")) {
		return []string{}, true, true
	}
	if err := json.Unmarshal(rawIDs, &confirmed); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
		return nil, false, false
	}
	return confirmed, true, true
}

// InternalEraseUserHandler handles POST /internal/users/:user_id/erase.
//
// 🔑 THE GAP THIS CLOSES. Before today, ciphera-id's EraseAccount reached
// exactly TWO pulse tables — notification_receipts and, by cascade,
// notification_deliveries — through the scrub endpoint next door. Everything
// else keyed to that user survived indefinitely: their organization_members
// rows, their notification preferences and digest claims, and their plaintext
// email in org_audit_log.actor_email. No code path in the service reached any
// of it.
//
// ⚠️ MOUNTED ON /internal, NOT /internal/admin, AND THAT IS DELIBERATE. This is
// a service-to-service call from ciphera-id with no human operator behind it, so
// it follows the nil-actor pattern of scrub-notifications and
// /internal/organizations/:id — not adminActor's X-Operator-Id contract, which
// exists precisely because Warden's routes DO have a human to attribute.
//
// Idempotent by construction: the tombstone upserts and every delete is a
// no-op on a second pass. A repeat call returns first_erasure=false.
//
// 🔴 PULSE-91 (design §7 Phase 4, 27-09-2026 log entry). The sole-owner rule
// now lives here, not in ciphera-id: without confirmed_organization_ids
// PRESENT in the body — absent key, or no body at all — this is EXACTLY
// today's handler, byte for byte — the legacy path ciphera-id's
// erasure-intent retries call AFTER the account row is already gone, and
// after Phase 5 makes ciphera-id's own legacy org-delete call answer 409,
// that path must keep answering exactly as it always has. WITH the key
// present — even `[]` or an explicit `null` — the account may not be erased
// until every team it solely owns is accounted for — see
// deleteAgreedSoleOwnedTeams.
//
// importNotifier is M13's producer (design §3.10c): an import this erasure fails with
// connector_erased is told to the site's integrations.manage members once the step has committed.
// Nil tells nobody.
func InternalEraseUserHandler(db *database.Client, messaging MessagingEraser, alerter *alerts.Alerter, importNotifier *dataimport.Notifier) gin.HandlerFunc {
	return func(c *gin.Context) {
		userID := c.Param("user_id")
		if _, err := uuid.Parse(userID); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "user_id must be a valid UUID"})
			return
		}

		confirmedOrgIDs, confirmedPresent, ok := decodeEraseConfirmedOrgIDs(c)
		if !ok {
			// decodeEraseConfirmedOrgIDs has already written the 400.
			return
		}

		var organizationsDeleted []gin.H
		if confirmedPresent {
			deleted, handled := deleteAgreedSoleOwnedTeams(c, db, messaging, alerter, userID, confirmedOrgIDs)
			if handled {
				// The 409 refusal or the 502 partial-failure has already been
				// written; the account must not be touched.
				return
			}
			organizationsDeleted = deleted
		}

		ctx := c.Request.Context()
		var counts database.UserErasureCounts

		// ── 1. TOMBSTONE FIRST ────────────────────────────────────────────
		//
		// 🔴 THE ORDER IS THE CORRECTNESS PROPERTY, NOT A STYLE CHOICE.
		// EnsureMembership re-creates an organization_members row from any
		// still-valid session JWT when the lookup misses. Access tokens live 15
		// minutes; refresh tokens 30 days. Delete the membership before this
		// row exists and it can grow back DURING the erase — which is exactly
		// how 14 orphaned organization mirrors accumulated on 25-08-2026 before
		// migration 162 closed the same hole on the org axis.
		//
		// This is also the only step whose failure is fatal: without the
		// tombstone, everything below is undone by the next request the erased
		// user's browser makes.
		first, err := db.TombstoneUser(ctx, userID)
		if err != nil {
			slog.Error("user erasure: tombstone failed, refusing to continue",
				"error", err, "user_id", userID, "component", "gdpr")
			c.JSON(http.StatusInternalServerError, gin.H{
				"error": "could not record the erasure; nothing was deleted",
			})
			return
		}
		counts.Tombstoned = first

		// ── 2. enumerate the orgs BEFORE the memberships are gone ─────────
		//
		// Read first: step 3 is what makes this unanswerable afterwards, and
		// the count is what the response reports as organizations_affected.
		orgIDs, err := db.ListOrgIDsByUserID(ctx, userID)
		if err != nil {
			// Not fatal. The tombstone is written, so nothing can resurrect;
			// losing the org list costs a number in the response, not safety.
			slog.Warn("user erasure: could not enumerate organizations",
				"error", err, "user_id", userID, "component", "gdpr")
		}
		counts.OrganizationsAffected = len(orgIDs)

		// ── 3-7. the cascade ──────────────────────────────────────────────
		//
		// Each step records what it removed and a failure does NOT abort the
		// rest: a partial erasure that gets further is strictly better than one
		// that stops at the first error, and the response reports every count
		// so a partial can never be READ as complete. The caller decides.
		//
		// ⚠️ Deletion goes through the DATA LAYER, never through
		// InternalRemoveMemberHandler — that handler writes a NEW org_audit_log
		// row carrying the erased user's uuid in its payload, so reusing it
		// would have the cascade re-record the person it just erased.
		type step struct {
			name string
			run  func() (int64, error)
			into *int64
		}
		// ── Phase 2: the Iris erasure hop (spec §10, the same-change rule) ──
		//
		// Iris owns live notification data now; its /internal/v1/erasure/user
		// hard-deletes receipts/prefs/endpoints/claims and tombstones the
		// recipient (R-11), idempotently. The LOCAL deletes below stay until
		// R2 drops the legacy tables — a user erased in the R1→R2 window has
		// pre-repoint rows only the local deletes can reach. Failure here is
		// non-fatal like every cascade step: the counts say what happened.
		irisHopFailed := false
		if configured(messaging) {
			if raw, err := messaging.EraseUser(ctx, userID); err != nil {
				irisHopFailed = true
				slog.Error("user erasure: iris hop failed", "error", err, "user_id", userID, "component", "gdpr")
			} else {
				var hop struct {
					Erased struct {
						Receipts             int `json:"receipts"`
						PreferenceModes      int `json:"preference_modes"`
						RecipientPreferences int `json:"recipient_preferences"`
						DigestClaims         int `json:"digest_claims"`
					} `json:"erased"`
				}
				_ = json.Unmarshal(raw, &hop)
				counts.NotificationReceipts += int64(hop.Erased.Receipts)
				counts.NotificationPrefs += int64(hop.Erased.PreferenceModes + hop.Erased.RecipientPreferences)
				counts.NotificationDigests += int64(hop.Erased.DigestClaims)
			}
		} else if edition.IsCloud() {
			// * The Community Edition has no Iris: its notification data is its own (plan, Phase 3).
			slog.Error("user erasure: iris client unconfigured — live notification data NOT erased", "user_id", userID, "component", "gdpr")
		}

		// ── Team names (migration 260): FATAL, like the Iris hop ─────────
		//
		// The person's key row and every row sealed to or by them, names and
		// emails (migration 264), in every team, kept rows in teams they left
		// included, in one transaction.
		// 🔴 Not in the tolerant class below (design §5.8): the rows a person
		// sealed for their teammates are readable by those teammates, so an
		// erasure that skipped them must fail the call and be retried, never
		// answer ok:true with a readable name left behind. It runs BEFORE the
		// memberships go so the rows sealed FOR the person are counted here,
		// not removed unseen by the membership cascade. The retention sweep's
		// tombstone rules are the backstop for anything a crash leaves.
		teamNamesFailed := false
		if tn, err := db.EraseTeamNames(ctx, userID); err != nil {
			teamNamesFailed = true
			slog.Error("user erasure: team names step failed", "error", err, "user_id", userID, "component", "gdpr")
		} else {
			counts.TeamIdentityKeys, counts.TeamNamesSent, counts.TeamNamesReceived = tn.Keys, tn.SentRows, tn.ReceivedRows
			counts.TeamEmailsSent, counts.TeamEmailsReceived = tn.EmailsSent, tn.EmailsReceived
		}

		// The imports the data_imports step below failed connector_erased, for M13.
		var erasedImports []string
		for _, s := range []step{
			{"organization_members", func() (int64, error) { return db.DeleteOrgMembershipsByUserID(ctx, userID) }, &counts.Memberships},
			// R2: the legacy notification deletes are gone WITH their tables
			// (migration 171). The iris hop above is the erasure for all
			// notification data now, and it FAILS THE CALL on a failed hop —
			// the counts fields survive, iris-fed.
			{"org_audit_log.actor_email", func() (int64, error) { return db.ClearOrgAuditActorEmail(ctx, userID) }, &counts.AuditActorEmails},
			{"orphan sites", func() (int64, error) { return db.DeleteOrphanSitesByUserID(ctx, userID) }, &counts.OrphanSitesDeleted},
			// G17: the GSC connections THIS user authorised — the whole row
			// (their Google account's token and address), never the site's
			// aggregates. NULL-connector rows are left alone; see the method.
			{"gsc_connections", func() (int64, error) { return db.DeleteGSCConnectionsByConnector(ctx, userID) }, &counts.GSCConnections},
			// The imports THIS user connected: the person, their account label and the
			// credential go, a live import fails connector_erased — and the row and its
			// imported history STAY. The deliberate opposite of the GSC step above: an
			// import row owns organization history, a GSC connection row does not. The
			// credential is queued for revocation at its source in the same statement
			// (migration 195's trigger), as is any credential held by an import of the
			// orphan sites deleted above.
			//
			// It also forgets the person as the STARTER of any import (migration 198), failing
			// nothing for that: a starter holds no credential.
			{"data_imports", func() (int64, error) {
				n, failed, err := db.SeverDataImportConnector(ctx, userID)
				erasedImports = failed
				return n, err
			}, &counts.DataImports},
			// Migration 180. Nothing else would ever delete this row: there is
			// no users table to cascade from, so a per-user table that is not
			// named here survives an erasure forever.
			{"user_preferences", func() (int64, error) { return db.DeleteUserPreferencesByUserID(ctx, userID) }, &counts.UserPreferences},
			// MCP design §3.8: a connected assistant is this user's own act of
			// consent and carries their id, so unlike an API key it does NOT
			// outlive them. The delete takes its tokens and usage rows with it.
			{"mcp_grants", func() (int64, error) { return db.DeleteMCPGrantsByUserID(ctx, userID) }, &counts.MCPConnections},
			// Migration 267 (Barry, PUL-78): the person's questions and answers are theirs and go with them; the
			// notes they wrote belong to their team and stay, without an author.
			{"barry_turns", func() (int64, error) { return db.DeleteBarryTurnsByUserID(ctx, userID) }, &counts.BarryTurns},
			{"barry_notes.created_by", func() (int64, error) { return db.EraseBarryNoteAuthors(ctx, userID) }, &counts.BarryNoteAuthors},
			// Migration 318: a site connection (the WordPress plugin's) is its site's, so it stays and keeps
			// working; only who approved it is forgotten (the security review's S20).
			{"site_connections.approved_by", func() (int64, error) { return db.EraseSiteConnectionApprovers(ctx, userID) }, &counts.SiteConnectionApprovers},
		} {
			n, err := s.run()
			if err != nil {
				slog.Error("user erasure: step failed", "error", err,
					"step", s.name, "user_id", userID, "component", "gdpr")
				continue
			}
			*s.into += n
		}

		// * M13-d: connector_erased is told, after the sever committed. The erased person's
		// * membership is already gone (the first step above), so the audience is the site's
		// * integrations.manage members; a failed produce is logged and never fails the erasure.
		importNotifier.StoppedByErasure(c.Request.Context(), erasedImports)

		slog.Info("user erasure complete", "user_id", userID, "first", first,
			"orgs", counts.OrganizationsAffected, "memberships", counts.Memberships,
			"receipts", counts.NotificationReceipts, "prefs", counts.NotificationPrefs,
			"digests", counts.NotificationDigests, "audit_emails", counts.AuditActorEmails,
			"orphan_sites", counts.OrphanSitesDeleted, "gsc_connections", counts.GSCConnections,
			"mcp_connections", counts.MCPConnections, "data_imports", counts.DataImports,
			"barry_turns", counts.BarryTurns, "barry_note_authors", counts.BarryNoteAuthors,
			"site_connection_approvers", counts.SiteConnectionApprovers,
			"team_identity_keys", counts.TeamIdentityKeys, "team_names_sent", counts.TeamNamesSent,
			"team_names_received", counts.TeamNamesReceived, "team_emails_sent", counts.TeamEmailsSent,
			"team_emails_received", counts.TeamEmailsReceived, "component", "gdpr")

		// 🔴 A FAILED IRIS HOP FAILS THE CALL (review finding, confirmed): the
		// live notification data lives in Iris now, and id-backend's saga
		// records a clean erasure — and never retries — on any 2xx ok:true.
		// Answering 200 here would convert one Iris deploy-window blip into a
		// permanent, silently-unfinished Art. 17 erasure. A 500 makes the saga
		// write its intent row and retry; every step here is idempotent.
		//
		// The team names step fails the call for the same reason (see above).
		if irisHopFailed || teamNamesFailed {
			reason := "iris erasure hop failed; local steps ran, retry required"
			switch {
			case irisHopFailed && teamNamesFailed:
				reason = "iris erasure hop and team names erasure failed; the other local steps ran, retry required"
			case teamNamesFailed:
				reason = "team names erasure failed; the other steps ran, retry required"
			}
			c.JSON(http.StatusInternalServerError, gin.H{
				"ok": false, "user_id": userID,
				"error":  reason,
				"erased": counts,
			})
			return
		}

		body := gin.H{
			"ok":            true,
			"user_id":       userID,
			"first_erasure": first,
			"erased":        counts,
			// Stated on the wire, not only in a comment, because the caller is
			// entitled to know the cascade is not total. api_keys.created_by_user_id
			// is a NOT NULL column holding an orphaned uuid: deleting the key
			// would break a live integration belonging to a SURVIVING
			// organization, and after erasure the uuid resolves to nobody.
			// (notification_webhooks.created_by left this list with its table in
			// Phase 7, migration 172 — there is no row left to retain.)
			"deliberately_retained": []string{
				"api_keys.created_by_user_id",
				"sites.user_id on org-owned sites (frozen creator record)",
				// G17's honest remainder: pre-migration-168 connections never
				// recorded who authorised them, and pulse cannot compare
				// addresses it never learns — severing them on a guess would
				// damage a surviving customer. Closes only by reconnect.
				"gsc_connections.google_email on rows with no recorded connector (pre-28-08-2026)",
			},
		}
		// PULSE-91 (§7 Phase 4): only present when the caller went through
		// the confirmed_organization_ids path at all — the legacy body must
		// stay byte-identical to before this field existed.
		if confirmedPresent {
			if organizationsDeleted == nil {
				organizationsDeleted = []gin.H{}
			}
			body["organizations_deleted"] = organizationsDeleted
		}
		// PUL-21: drop this person's stale-if-error avatar copy, so no copy
		// outlives the account (best effort; it would also go on the next
		// successful lookup, or after 30 days).
		avatarResolver.Forget(ctx, userID)
		c.JSON(http.StatusOK, body)
	}
}

// deleteAgreedSoleOwnedTeams is the Phase 4 (§7) half of
// InternalEraseUserHandler: when the caller named confirmed_organization_ids
// (even `[]`), the account may not be erased until every team it solely owns
// is accounted for.
//
// Returns the teams it destroyed, in the order they went, and whether it
// already wrote the HTTP response — a 409 refusal (nothing changed) or a 502
// naming the stage a cascade failed at, with the teams destroyed before that
// failure. `handled=true` means the caller must return immediately and erase
// nothing.
func deleteAgreedSoleOwnedTeams(c *gin.Context, db *database.Client, messaging MessagingEraser, alerter *alerts.Alerter, userID string, confirmed []string) (deleted []gin.H, handled bool) {
	ctx := c.Request.Context()

	teams, err := db.ListSoleOwnerTeams(ctx, userID)
	if err != nil {
		slog.Error("user erasure: could not read erase blockers", "error", err, "user_id", userID, "component", "gdpr")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not check what this account owns"})
		return nil, true
	}
	blockers := buildSoleOwnerEntries(ctx, db, teams)
	if len(blockers) > 0 && !eraseBlockersAgreed(blockers, confirmed) {
		c.JSON(http.StatusConflict, gin.H{
			"error":         "owns_organizations",
			"message":       "Transfer or delete what this account owns first.",
			"organizations": blockers,
		})
		return nil, true
	}

	deleted = make([]gin.H, 0, len(blockers))
	deps := TeamDeleteDeps{DB: db, Alerter: alerter, Messaging: messaging}
	for _, b := range blockers {
		if _, err := DeleteTeamCascade(ctx, deps, b.ID, TeamDeleteOpts{AuditReason: "account_deletion"}); err != nil {
			stage := ""
			if tderr, ok := AsTeamDeleteError(err); ok {
				stage = string(tderr.Stage)
			}
			slog.Error("user erasure: team delete cascade failed; account not erased",
				"error", err, "user_id", userID, "orgID", b.ID, "stage", stage, "component", "gdpr")
			c.JSON(http.StatusBadGateway, gin.H{
				"error":                 "workspace_delete_failed",
				"organization_id":       b.ID,
				"stage":                 stage,
				"organizations_deleted": deleted,
			})
			return nil, true
		}
		deleted = append(deleted, gin.H{"id": b.ID, "name": b.Name})
	}

	// A team created between the read above and now would not have been in
	// `blockers` and cannot have been agreed to — re-check before erasing
	// the person, exactly as ciphera-id's own cascade re-checks after
	// cascadeSoleOwnedWorkspaces (account_delete_cascade.go there).
	remaining, err := db.ListSoleOwnerTeams(ctx, userID)
	if err != nil {
		slog.Error("user erasure: could not re-check erase blockers", "error", err, "user_id", userID, "component", "gdpr")
		c.JSON(http.StatusInternalServerError, gin.H{"error": "could not check what this account owns"})
		return nil, true
	}
	if len(remaining) > 0 {
		c.JSON(http.StatusConflict, gin.H{
			"error":         "owns_organizations",
			"message":       "Transfer or delete what this account owns first.",
			"organizations": buildSoleOwnerEntries(ctx, db, remaining),
		})
		return nil, true
	}

	return deleted, false
}
