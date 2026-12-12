package api

import "github.com/ciphera/pulse-backend/internal/database"

// DefaultTeamID picks which team GET /api/v1/me calls default_team_id
// (PULSE-89, §7 Phase 2 item 7) — re-homed from Ciphera ID's primaryOrg
// (id-backend internal/api/token_issuance.go:71-80, per the design doc §4.3).
//
// 🔑 ONE DEFINITION, ON PURPOSE. token_issuance.go's own comment records why
// two definitions of "the default team" were a bug the last time this rule
// was expressed twice: ID's primaryOrg and this service's own membership
// table answered the same question from two different sources, and whichever
// one a caller happened to read could disagree with the other. Re-homing the
// rule as a single pure function — called by GET /me now, and by
// ensure-default from Phase 5 — makes that structurally impossible. The
// ORDER BY in database.ListUserTeams is the only OTHER place this rule is
// expressed, and it is what "the given order" below means; that ordering is
// tested separately, by ListUserTeams' own DB test.
//
// The rule: the first team, in the order it is given, whose onboarding is
// complete; else the first team; else nil when there are no teams at all.
// A pointer, not an empty string, because "no default" and "the default is
// this id" must never share a sentinel value (a bare empty organization id
// is not a real team either way, so a caller that dereferences without a nil
// check gets a compile error, not a silently wrong id).
func DefaultTeamID(teams []database.UserTeam) *string {
	for _, t := range teams {
		if t.OnboardingCompletedAt != nil {
			id := t.OrganizationID
			return &id
		}
	}
	if len(teams) > 0 {
		id := teams[0].OrganizationID
		return &id
	}
	return nil
}
