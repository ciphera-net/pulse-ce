package api

import (
	"context"

	"github.com/ciphera/pulse-backend/internal/avatars"
)

// avatarResolver answers other people's avatar seeds (PUL-21 step 2). Set once
// at boot, like SetSessionIntrospector; nil (no ciphera-id configured, and in
// tests) answers empty maps, so everyone is drawn from their user id.
var avatarResolver *avatars.Resolver

// SetAvatarResolver installs the resolver the person-bearing routes use.
func SetAvatarResolver(r *avatars.Resolver) { avatarResolver = r }

// avatarSeedsFor is the `avatar_seeds` map a route returns beside the ids it
// already shows: { user_id: seed } for those who generated one. The route's own
// permission check is the authorisation; this only looks up what it returns.
func avatarSeedsFor(ctx context.Context, userIDs []string) map[string]string {
	return avatarResolver.Seeds(ctx, userIDs)
}
