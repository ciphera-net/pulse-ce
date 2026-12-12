package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/ciphera/pulse-backend/internal/alerts"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/edition"
)

// PULSE-91 (design §7 Phase 4, 27-09-2026 log entry): the team-delete cascade,
// originally pulled out of the legacy ciphera-id-facing delete handler so it
// has exactly ONE implementation. That legacy handler is gone (PULSE-94 Phase
// 7 — Pulse is the sole writer of teams and ciphera-id's own delete webhook
// no longer exists to call it); the two callers left are the customer-facing
// DeleteOrganizationHandler (organizations.go) and the erase-with-agreement
// path in user_erase.go, which deletes each confirmed team through this SAME
// cascade before it erases the person, and needs to tell the caller WHICH
// STAGE failed and how many teams were destroyed before it did.

// TeamDeleteStage names the step of the cascade a failure happened at — the
// erase-with-agreement path (user_erase.go) reports this on the wire so a
// caller who watched a cascade fail partway through knows what to look at,
// not merely that something went wrong.
type TeamDeleteStage string

const (
	StageBillingRead        TeamDeleteStage = "billing_read"
	StageSubscriptionCancel TeamDeleteStage = "subscription_cancel"
	StageSites              TeamDeleteStage = "sites"
	StageIris               TeamDeleteStage = "iris"
	StageAPIKeys            TeamDeleteStage = "api_keys"
	StageMCPGrants          TeamDeleteStage = "mcp_grants"
	StageMembers            TeamDeleteStage = "members"
	StageRoles              TeamDeleteStage = "roles"
	StageOrganizationRow    TeamDeleteStage = "organization_row"
	StageBilling            TeamDeleteStage = "billing"
)

// TeamDeleteError is what DeleteTeamCascade returns on a fatal step. Message
// is the exact customer/caller-facing text the legacy handler has always
// answered with for that step — carried on the error itself so the thin
// wrapper in billing_handlers.go can reproduce today's response body without
// re-deriving it, and so the erase path can put it straight on its own 502.
type TeamDeleteError struct {
	Stage   TeamDeleteStage
	Message string
	Err     error
}

func (e *TeamDeleteError) Error() string {
	return fmt.Sprintf("team delete cascade: stage %s: %v", e.Stage, e.Err)
}

func (e *TeamDeleteError) Unwrap() error { return e.Err }

// TeamDeleteDeps is the cascade's collaborators — unchanged from the four
// parameters InternalDeleteOrganizationHandler took before this extraction.
type TeamDeleteDeps struct {
	DB      *database.Client
	Cfg     *config.Config
	Alerter *alerts.Alerter
	// Messaging erases the team's notification data held by the delivery service (Cloud: Iris). Nil in the
	// Community Edition, whose notification data lives in Pulse's own database.
	Messaging MessagingEraser
}

// TeamDeleteOpts carries what differs between the two callers.
type TeamDeleteOpts struct {
	// AuditReason is recorded on the org_deleted audit payload's "reason" key
	// ONLY when set. The legacy ciphera-id webhook leaves it empty — its
	// payload is unchanged from before this extraction. The erase-with-
	// agreement path (user_erase.go) sets it to "account_deletion", mirroring
	// ciphera-id's own cascadeSoleOwnedWorkspaces, which tags every workspace
	// it destroys as part of an account deletion the same way.
	AuditReason string
}

// TeamDeleteResult reports what the cascade did. Every count is present even
// on a fully idempotent no-op retry — FirstDelete is what tells the two apart.
type TeamDeleteResult struct {
	FirstDelete            bool
	SubscriptionCanceled   string
	SitesDeleted           int64
	InvoicesAnonymized     int64
	APIKeysDeleted         int64
	MCPConnectionsDeleted  int64
	MembersDeleted         int64
	RolesDeleted           int64
	OrganizationRowDeleted int64
}

// DeleteTeamCascade destroys everything Pulse holds for one team: sites,
// live notification data (via Iris), API keys, MCP connections, member and
// role mirrors, its billing row, and finally Pulse's own `organizations` row
// — in that order, cancelling any live Mollie subscription first. It is
// idempotent: a repeat call after a first success is a clean no-op
// (FirstDelete=false, every count zero) rather than an error.
//
// It ABORTS at the first fatal step — the billing read, a Mollie cancel
// failure, or any of the delete statements — leaving everything from that
// point on untouched, so a retry (or, on the erase path, the caller refusing
// to erase the person) can pick the job back up. Two steps are explicitly
// NON-FATAL, exactly as before this extraction: anonymizing invoices, and the
// iris-disabled warning path (a configured Iris client that FAILS the call IS
// fatal — only "no client configured" is not).
//
// 🔴 PULSE-94 Phase 7: NO MORE TOMBSTONE. This used to write
// `deleted_organizations` as its first statement (F-D3, migration 162) so
// EnsureMembership's self-heal could not resurrect a member row mid-cascade.
// That self-heal — and every other writer capable of re-creating a
// membership row from a stale claim — is deleted in the same phase, so there
// is nothing left racing this cascade that a tombstone would have closed.
// What replaces it: the `organizations` row delete moves to be the LAST
// statement this function runs, so migration 200's foreign key
// (ON DELETE CASCADE from organization_members and organization_roles) is a
// final structural sweep behind the explicit per-table deletes below, and
// FirstDelete is read off THAT statement's own RowsAffected — a retry that
// finds the row already gone is exactly what firstDelete=false always meant.
func DeleteTeamCascade(ctx context.Context, deps TeamDeleteDeps, orgID string, opts TeamDeleteOpts) (TeamDeleteResult, error) {
	var result TeamDeleteResult
	db := deps.DB

	// Cancel the live subscription first. If a real subscription id exists and
	// the Mollie cancel fails (and it's not already gone), ABORT the delete with
	// a 500 + ops alert — deleting the billing row while a Mollie subscription
	// keeps charging a now-deleted org is a money-leak we must not create (P2-26).
	//
	// F-D2 (25-08-2026): a billing-row READ error aborts too. It used to
	// log-and-fall-through — but GetOrganizationBilling returns nil for both
	// "no row" (free tier, legitimate) and "query failed" (3s timeout, a
	// Vault credential expiry, a CNPG failover), so a transient blip skipped
	// this exact guard and then DeleteOrganizationBilling erased the only
	// local copy of the subscription id: an orphaned live Mollie subscription
	// with no pointer, invisible even to the reconciler.
	orgBilling, err := db.GetOrganizationBilling(ctx, orgID)
	if err != nil {
		slog.Error("get org billing for cleanup failed — aborting delete", "error", err, "orgID", orgID)
		return result, &TeamDeleteError{Stage: StageBillingRead, Message: "Failed to read billing state; org deletion aborted", Err: err}
	}
	if orgBilling != nil && orgBilling.BillingCustomerID != "" && orgBilling.BillingSubscriptionID != "" {
		if err := cancelTeamSubscription(ctx, orgBilling.BillingCustomerID, orgBilling.BillingSubscriptionID); err != nil {
			slog.Error("cancel subscription failed during org delete — aborting", "error", err, "orgID", orgID, "subscriptionID", orgBilling.BillingSubscriptionID)
			deps.Alerter.FireAsync(alerts.Alert{
				Type:     alerts.SubscriptionCanceled,
				Severity: alerts.Critical,
				Title:    "Org delete blocked: Mollie cancel failed",
				Details:  fmt.Sprintf("Organization: %s\nSubscription: %s\nError: %s\nThe live subscription must be canceled manually before the org can be deleted.", orgID, orgBilling.BillingSubscriptionID, err.Error()),
			})
			return result, &TeamDeleteError{Stage: StageSubscriptionCancel, Message: "Failed to cancel subscription; org deletion aborted", Err: err}
		}
		result.SubscriptionCanceled = orgBilling.BillingSubscriptionID
	}

	// Delete all sites (cascades to events, goals, funnels, uptime monitors, annotations, journeys, report schedules).
	sitesDeleted, err := db.DeleteSitesByOrganizationID(ctx, orgID)
	if err != nil {
		slog.Error("delete org sites failed", "error", err, "orgID", orgID)
		return result, &TeamDeleteError{Stage: StageSites, Message: "Failed to delete sites", Err: err}
	}
	result.SitesDeleted = sitesDeleted
	if sitesDeleted > 0 {
		slog.Info("deleted org sites", "orgID", orgID, "count", sitesDeleted)
	}

	// Delete v2 notification data.
	//
	// Phase 2 (§10): the LIVE data lives in Iris — forward the org hop
	// (events + mirror memberships die there; recipients survive, a
	// person can be in two orgs; ledger untouched). The local deletes
	// below still clear pre-repoint rows until R2 drops the tables.
	if configured(deps.Messaging) {
		if raw, err := deps.Messaging.EraseOrg(ctx, orgID); err != nil {
			// 🔴 Fail the call (review finding): ciphera-id retries org
			// deletion until it gets a 2xx, and everything before this
			// point is idempotent on a re-run. A 204 here would record the
			// org as deleted while its events and mirror rows survive in
			// Iris permanently.
			slog.Error("org delete: iris erasure hop failed — refusing to report the delete complete",
				"error", err, "orgID", orgID)
			return result, &TeamDeleteError{Stage: StageIris, Message: "iris erasure hop failed; retry", Err: err}
		} else {
			slog.Info("org delete: iris erasure hop complete", "orgID", orgID, "counts", string(raw))
		}
	} else if edition.IsCloud() {
		slog.Error("org delete: iris client unconfigured — live notification data NOT erased", "orgID", orgID)
	}
	// R2/Phase 7: every legacy notification table is gone now — events and
	// category_settings with migration 171, notification_webhooks with 172 —
	// and the iris hop above owns org notification erasure outright. The
	// DeleteWebhooksByOrganizationID call that stood here was the last
	// consumer keeping that table alive; it went in the same change-set.

	// Anonymize invoice PII columns (GDPR Art. 17 + Belgian VAT retention).
	invoicesAnonymized, err := db.AnonymizeInvoicesForOrganization(ctx, orgID)
	if err != nil {
		slog.Error("anonymize invoices failed during org delete", "error", err, "orgID", orgID)
	} else if invoicesAnonymized > 0 {
		slog.Info("anonymized invoices for deleted org", "orgID", orgID, "rows", invoicesAnonymized)
	}
	result.InvoicesAnonymized = invoicesAnonymized

	// F-D3 (25-08-2026): the mirrors and credentials the handler used to
	// leave behind forever (measured: 14 orphaned mirror org ids, and API
	// keys that keep authenticating for a nonexistent tenant until
	// expires_at). api_keys first — role_id is ON DELETE RESTRICT, so even a
	// revoked key pins its role row and would block the roles delete below
	// (and, transitively, the organizations row delete's own cascade).
	keysDeleted, err := db.DeleteAPIKeysByOrganizationID(ctx, orgID)
	if err != nil {
		slog.Error("delete org api keys failed", "error", err, "orgID", orgID)
		return result, &TeamDeleteError{Stage: StageAPIKeys, Message: "Failed to delete API keys", Err: err}
	}
	result.APIKeysDeleted = keysDeleted
	// * MCP connections, with their tokens and usage rows (cascade). No FK
	// * orders them against members or roles; they sit beside the keys.
	connectionsDeleted, err := db.DeleteMCPGrantsByOrganizationID(ctx, orgID)
	if err != nil {
		slog.Error("delete org mcp connections failed", "error", err, "orgID", orgID)
		return result, &TeamDeleteError{Stage: StageMCPGrants, Message: "Failed to delete connections", Err: err}
	}
	result.MCPConnectionsDeleted = connectionsDeleted
	// Members and roles: explicit deletes for their own counts (the audit
	// payload below reports them), even though migration 200's foreign key
	// would sweep any that survived when the organizations row goes below.
	membersDeleted, err := db.DeleteOrgMembersByOrganizationID(ctx, orgID)
	if err != nil {
		slog.Error("delete org member mirrors failed", "error", err, "orgID", orgID)
		return result, &TeamDeleteError{Stage: StageMembers, Message: "Failed to delete members", Err: err}
	}
	result.MembersDeleted = membersDeleted
	rolesDeleted, err := db.DeleteOrgRolesByOrganizationID(ctx, orgID)
	if err != nil {
		slog.Error("delete org role mirrors failed", "error", err, "orgID", orgID)
		return result, &TeamDeleteError{Stage: StageRoles, Message: "Failed to delete roles", Err: err}
	}
	result.RolesDeleted = rolesDeleted

	// Billing row before the organizations row: organization_billing carries
	// no foreign key to organizations (a bare org_id column, by design — see
	// its own migration), so there is no ordering constraint between the two,
	// and doing it here keeps the LAST statement this function runs the
	// organizations row itself.
	if err := db.DeleteOrganizationBilling(ctx, orgID); err != nil {
		slog.Error("delete org billing failed", "error", err, "orgID", orgID)
		return result, &TeamDeleteError{Stage: StageBilling, Message: "Failed to delete billing data", Err: err}
	}

	// LAST: Pulse's own `organizations` row — the record, not a mirror, since
	// Phase 5. Deleting it here, after everything above, means migration
	// 200's ON DELETE CASCADE only ever sweeps rows this function's own
	// explicit deletes somehow missed, and RowsAffected on THIS statement is
	// what FirstDelete is read from: a retry that finds the row already gone
	// affected zero rows, exactly as a repeat call has always reported.
	orgRowDeleted, err := db.DeleteOrganizationRow(ctx, orgID)
	if err != nil {
		slog.Error("delete org row failed", "error", err, "orgID", orgID)
		return result, &TeamDeleteError{Stage: StageOrganizationRow, Message: "Failed to delete the team", Err: err}
	}
	result.OrganizationRowDeleted = orgRowDeleted
	result.FirstDelete = orgRowDeleted > 0

	// F-D6: the audit row moves to AFTER the work and records what actually
	// happened — it used to be written first with a nil payload, so an org
	// whose deletion ABORTED still carried an "org_deleted" entry saying
	// nothing. Written when this run did anything (first deletion or a retry
	// that found leftovers); a pure idempotent re-run stays quiet.
	if result.FirstDelete || result.SubscriptionCanceled != "" || result.SitesDeleted > 0 || result.InvoicesAnonymized > 0 ||
		result.APIKeysDeleted > 0 || result.MCPConnectionsDeleted > 0 || result.MembersDeleted > 0 || result.RolesDeleted > 0 || result.OrganizationRowDeleted > 0 {
		payload := map[string]interface{}{
			"sites_deleted":            result.SitesDeleted,
			"invoices_anonymized":      result.InvoicesAnonymized,
			"api_keys_deleted":         result.APIKeysDeleted,
			"mcp_connections_deleted":  result.MCPConnectionsDeleted,
			"members_deleted":          result.MembersDeleted,
			"roles_deleted":            result.RolesDeleted,
			"organization_row_deleted": result.OrganizationRowDeleted > 0,
			"subscription_canceled":    result.SubscriptionCanceled,
			"first_delete":             result.FirstDelete,
		}
		// PULSE-91 (§7 Phase 4): tag the audit row with WHY this cascade ran,
		// only when the caller set it — the legacy ciphera-id webhook payload
		// must stay byte-identical to before this extraction.
		if opts.AuditReason != "" {
			payload["reason"] = opts.AuditReason
		}
		if err := db.InsertAuditLog(ctx, orgID, nil, nil, "org_deleted", "organization", payload); err != nil {
			slog.Error("audit log write failed", "error", err, "action", "org_deleted", "orgID", orgID)
		}
	}

	return result, nil
}

// AsTeamDeleteError unwraps err into a *TeamDeleteError, if it is (or wraps)
// one. A small helper so every caller uses the same errors.As call.
func AsTeamDeleteError(err error) (*TeamDeleteError, bool) {
	var tderr *TeamDeleteError
	if errors.As(err, &tderr) {
		return tderr, true
	}
	return nil, false
}
