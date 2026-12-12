// Package sessionmark reads the ended-session marks Ciphera ID writes, so an
// access token whose session has ended stops working on Pulse at once instead of
// living out its 15 minutes (07-11-2026).
//
// 🔴 THE KEYS ARE CIPHERA ID'S. id-backend's internal/sessionmark writes them at
// every revocation that ends a session (password, email and recovery changes,
// sign-outs, an operator's revoke or disable, erasure) into the Redis both
// services share, and this package is a read-only copy of its names and rules.
// The literals are pinned by a test on each side: a rename on one side would
// silently turn this check into a no-op.
//
//   - auth:sessions-ended:<user id> = unix seconds: every session of the account
//     ended then; a token issued in an EARLIER second is refused, one from the
//     same second is a sign-in right after and survives.
//   - auth:session-ended:<sid> present: that session (refresh family) ended.
//
// Reading fails OPEN by ruling: an error accepts the token, which is the
// behaviour before marks existed, and the caller counts it.
//
// In the Community Edition there is no Ciphera ID: its own accounts
// (internal/ceauth) write the same two marks, through UserKey and SessionKey.
package sessionmark

import (
	"context"
	"strconv"

	"github.com/redis/go-redis/v9"
)

const (
	userKeyPrefix    = "auth:sessions-ended:"
	sessionKeyPrefix = "auth:session-ended:"
)

// UserKey is Ciphera ID's mark for "every session of this account ended".
func UserKey(userID string) string { return userKeyPrefix + userID }

// SessionKey is Ciphera ID's mark for "this session (refresh family) ended".
func SessionKey(sid string) string { return sessionKeyPrefix + sid }

// Ended reports whether a token of userID, belonging to session sid (may be
// empty) and issued at iat (unix seconds), belongs to a session that has ended.
// One round trip. An error means "could not tell".
func Ended(ctx context.Context, rdb redis.Cmdable, userID, sid string, iat int64) (bool, error) {
	keys := []string{UserKey(userID)}
	if sid != "" {
		keys = append(keys, SessionKey(sid))
	}
	vals, err := rdb.MGet(ctx, keys...).Result()
	if err != nil {
		return false, err
	}
	if v, ok := vals[0].(string); ok {
		if at, perr := strconv.ParseInt(v, 10, 64); perr == nil && iat < at {
			return true, nil
		}
	}
	if len(vals) > 1 && vals[1] != nil {
		return true, nil
	}
	return false, nil
}
