//go:build community

package api

import "context"

// cancelTeamSubscription has nothing to cancel in the Community Edition: it has no billing, so no team carries a
// subscription.
func cancelTeamSubscription(context.Context, string, string) error { return nil }
