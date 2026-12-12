package api

import (
	"context"
	"encoding/json"
)

// What the API asks of the service that delivers notifications, as interfaces, so the community build compiles
// without Cloud's Iris client (Community Edition plan, Phase 1). Cloud passes *iris.MemberSync and *iris.Client; the
// Community Edition passes nothing, because its own sender (Phase 3) reads members and notification data from
// Pulse's database.

// MembershipPusher pushes a team's full member list to the delivery service after a member change (Cloud: Iris's
// MemberSync, whose 15-minute reconcile is the truth path; this is the fast path).
type MembershipPusher interface {
	PushOrgMembers(ctx context.Context, orgID string) error
}

// MessagingEraser erases what the delivery service holds for a person or a team (Cloud: Iris's erasure hops). The
// answer is the service's own counts.
type MessagingEraser interface {
	EraseUser(ctx context.Context, userID string) (json.RawMessage, error)
	EraseOrg(ctx context.Context, orgID string) (json.RawMessage, error)
}

// configured reports whether a collaborator is set: neither a nil interface nor a client that reports itself
// unconfigured (a nil *iris.Client or *iris.MemberSync says so through Enabled). It keeps a typed nil pointer passed
// as an interface from reading as configured.
func configured(v any) bool {
	if v == nil {
		return false
	}
	if e, ok := v.(interface{ Enabled() bool }); ok {
		return e.Enabled()
	}
	return true
}
