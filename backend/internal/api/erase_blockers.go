package api

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/gin-gonic/gin"
)

// PULSE-91 (design §7 Phase 4, 27-09-2026 log entry): the sole-owner rule for
// account deletion moves to Pulse, because the teams it reasons about live
// here (Phase 1). Two routes answer the same question for two different
// callers:
//
//   - GET /internal/users/:user_id/erase-blockers — ciphera-id, service to
//     service, gating DELETE /api/v1/auth/user and Warden's operator erase
//     BEFORE it spends the re-auth token, exactly as it does today.
//   - GET /api/v1/account/deletion-preview — the settings screen, directly,
//     session-authenticated, read-only (mirrors ciphera-id's own
//     DeletionPreviewHandler, which this supersedes once ID starts relaying).
//
// Both answer the SAME body: {"organizations":[SoleOwnerOrgEntry, ...]}. The
// wire shape below is ciphera-id's SoleOwnerOrgEntry / SoleOwnerOrgContents
// byte for byte (internal/api/user.go there, ~104-156) — pulse-frontend
// already renders it (lib/api/user.ts:29-51) and nothing about what it reads
// changes, only who computes it.

// orgActionTransferOwnership and orgActionDeleteWorkspace are the two values
// SoleOwnerOrgEntry.ActionRequired takes — wire values from ciphera-id's
// contract, not customer sentences, so they stay literal snake_case even
// though this package otherwise avoids the words they're built from in
// prose (PULSE-69).
const (
	orgActionTransferOwnership = "transfer_ownership"
	orgActionDeleteWorkspace   = "delete_workspace"
)

// SoleOwnerOrgContents is the readable part of a team: what a person would
// miss. Deliberately not a byte-for-byte mirror of OrganizationSummary above
// (a narrower cross-service wire shape, historically) — kept exactly as
// ciphera-id's SoleOwnerOrgContents so a client that already renders it needs
// no change.
type SoleOwnerOrgContents struct {
	SiteCount int `json:"site_count"`
	// Domains is capped (summaryDomainCap) and may be shorter than
	// SiteCount. `[]` when there are none, never null.
	Domains []string `json:"domains"`
	// PlanID and SubscriptionStatus are empty when the team has no billing
	// row at all — a failed read leaves the whole entry's Contents nil
	// instead (see the field below), so this being empty always means "no
	// billing row", never "could not check".
	PlanID             string `json:"plan_id,omitempty"`
	SubscriptionStatus string `json:"subscription_status,omitempty"`
}

// SoleOwnerOrgEntry is one team where the caller is the sole owner — one
// entry in the 409 body an erase attempt gets back, and in the deletion
// preview's list.
type SoleOwnerOrgEntry struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Slug        string `json:"slug"`
	MemberCount int    `json:"member_count"`
	OtherAdmins int    `json:"other_admins"`
	// ActionRequired is "transfer_ownership" when another admin could take
	// over, else "delete_workspace".
	ActionRequired string `json:"action_required"`
	// PromotableAdmins names the admins who could take over, oldest
	// membership first. Always present, `[]` when empty.
	PromotableAdmins []string `json:"promotable_admins"`
	// Contents is what the team HOLDS — sites and subscription. nil means
	// PULSE COULD NOT READ IT, never "the team is empty": those two render
	// identically to a reader, and saying somebody is about to lose nothing
	// immediately before they lose three sites is the one mistake this field
	// exists to prevent.
	Contents *SoleOwnerOrgContents `json:"contents,omitempty"`
}

// buildSoleOwnerEntries turns the raw rows ListSoleOwnerTeams reads into the
// wire shape above, reading each team's contents from readOrganizationContents
// below — the one place this package answers "what does this team hold?".
//
// 🔴 PULSE-94 Phase 7: readOrganizationContents used to be shared with
// InternalOrganizationSummaryHandler (organization_summary_internal.go,
// GET /internal/organizations/:id/summary), ciphera-id's account-deletion
// confirmation read — deleted with the rest of the legacy
// /internal/organizations/* surface. This is now its only caller.
func buildSoleOwnerEntries(ctx context.Context, db *database.Client, teams []database.SoleOwnerTeam) []SoleOwnerOrgEntry {
	out := make([]SoleOwnerOrgEntry, 0, len(teams))
	for _, t := range teams {
		entry := SoleOwnerOrgEntry{
			ID:               t.ID,
			Name:             t.Name,
			Slug:             t.Slug,
			MemberCount:      t.MemberCount,
			OtherAdmins:      t.OtherAdmins,
			PromotableAdmins: t.PromotableAdmins,
		}
		if t.OtherAdmins > 0 {
			entry.ActionRequired = orgActionTransferOwnership
		} else {
			entry.ActionRequired = orgActionDeleteWorkspace
		}

		contents, err := readOrganizationContents(ctx, db, t.ID)
		if err != nil {
			// Leave Contents nil — logged, never a zero struct (task §3):
			// a zero SiteCount here would read as "empty", not "unreadable".
			slog.Error("erase blockers: could not read what a team holds", "error", err, "orgID", t.ID)
		} else {
			entryContents := &SoleOwnerOrgContents{
				SiteCount: contents.SiteCount,
				Domains:   contents.Domains,
			}
			if contents.Billing != nil {
				entryContents.PlanID = contents.Billing.PlanID
				entryContents.SubscriptionStatus = contents.Billing.SubscriptionStatus
			}
			entry.Contents = entryContents
		}
		out = append(out, entry)
	}
	return out
}

// eraseBlockersAgreed reports whether confirmed names EVERY blocking team and
// only teams that MAY be agreed to.
//
// Mirrors ciphera-id's cascadeAgreed (internal/api/account_delete_cascade.go
// there) exactly: false when there are no blockers or nothing was confirmed;
// every blocker must be "delete_workspace" AND present in confirmed (a
// "transfer_ownership" team is never destroyed by an erase, agreed or not);
// an id in confirmed that names no current blocker is silently ignored — a
// team that appeared between the confirmation screen and the submit is never
// swept into an agreement nobody gave for IT.
func eraseBlockersAgreed(blockers []SoleOwnerOrgEntry, confirmed []string) bool {
	if len(blockers) == 0 || len(confirmed) == 0 {
		return false
	}
	agreed := make(map[string]struct{}, len(confirmed))
	for _, id := range confirmed {
		agreed[id] = struct{}{}
	}
	for _, b := range blockers {
		if b.ActionRequired != orgActionDeleteWorkspace {
			return false
		}
		if _, ok := agreed[b.ID]; !ok {
			return false
		}
	}
	return true
}

// InternalErasureBlockersHandler handles
// GET /internal/users/:user_id/erase-blockers — ciphera-id's read before it
// gates DELETE /api/v1/auth/user or Warden's operator erase.
func InternalErasureBlockersHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		userID, ok := RequireUUIDParam(c, "user_id")
		if !ok {
			return
		}
		ctx := c.Request.Context()

		teams, err := db.ListSoleOwnerTeams(ctx, userID)
		if err != nil {
			slog.Error("erase blockers: read failed", "error", err, "userID", userID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to read what this account owns"})
			return
		}

		c.JSON(http.StatusOK, gin.H{"organizations": buildSoleOwnerEntries(ctx, db, teams)})
	}
}

// DeletionPreviewHandler handles GET /api/v1/account/deletion-preview — the
// settings screen's own read, session-authenticated. It answers the SAME
// body InternalErasureBlockersHandler does for the same person: the
// confirmation a customer reads and the check that enforces it must never be
// free to disagree.
//
// User-scoped only: it never requires or reads X-Pulse-Team — what an
// account owns is not scoped to whichever team happens to be active in the
// dashboard right now.
func DeletionPreviewHandler(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		userID := c.GetString("userID")
		if userID == "" {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "Unauthorized"})
			return
		}
		ctx := c.Request.Context()

		teams, err := db.ListSoleOwnerTeams(ctx, userID)
		if err != nil {
			slog.Error("deletion preview: read failed", "error", err, "userID", userID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to read what this account owns"})
			return
		}

		c.JSON(http.StatusOK, gin.H{"organizations": buildSoleOwnerEntries(ctx, db, teams)})
	}
}

// summaryDomainCap bounds the domain list. The confirmation screen names what
// is about to be destroyed; past a couple of dozen names it stops being
// readable and starts being a wall of text, and `site_count` already carries
// the true total. The list is a courtesy, the count is the fact.
const summaryDomainCap = 25

// organizationContents is the raw material behind "what does this team
// hold?" — its live sites (domain-capped) and its billing row. A single
// struct, not two return values, so a caller cannot take only one half of
// the read.
type organizationContents struct {
	SiteCount int
	// Domains is capped at summaryDomainCap and never nil.
	Domains []string
	// Billing is nil when the team has no billing row at all — a real,
	// common state, never "we could not find out".
	Billing *database.OrganizationBilling
}

// readOrganizationContents performs the two reads every "what does this team
// hold" answer in this package is built from.
//
// 🔑 THE COUNT AND THE NAMES COME FROM ONE READ. `CountSitesByOrganizationID`
// counts EVERY row including soft-deleted ones, while `ListSitesByOrganizationID`
// filters `deleted_at IS NULL` — using both would let a workspace claim more
// sites than it can name, and the difference is invisible until somebody has a
// site in its 7-day grace window. The list is the single source here, and the
// count is its length.
func readOrganizationContents(ctx context.Context, db *database.Client, orgID string) (*organizationContents, error) {
	sites, err := db.ListSitesByOrganizationID(ctx, orgID)
	if err != nil {
		return nil, fmt.Errorf("list sites: %w", err)
	}

	// Never nil on the wire: a consumer calling .map() on this breaks on
	// null, and "no sites" is an empty list, not a missing field.
	domains := make([]string, 0, len(sites))
	for _, s := range sites {
		if len(domains) >= summaryDomainCap {
			break
		}
		domains = append(domains, s.Domain)
	}

	billing, err := db.GetOrganizationBilling(ctx, orgID)
	if err != nil {
		return nil, fmt.Errorf("get billing: %w", err)
	}

	return &organizationContents{SiteCount: len(sites), Domains: domains, Billing: billing}, nil
}
