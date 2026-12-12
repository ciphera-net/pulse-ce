// Package sendonce stores a retried tracker send once (tracker 1.10.0, PUL-87).
//
// ═══ WHY ═══
//
// On 17-11-2026 the cluster's ingress load balancer was deleted for 23 minutes and every pageview
// and custom event sent in that time was lost, because the tracker sent each one once. Tracker
// 1.10.0 sends an event again while the page stays open when the send failed before an answer or
// was answered 408, 429 or 5xx (an internal note).
// Every such event carries a fresh random `idempotency_key`, which the ingest handler already took
// as the event's id (resolveEventID).
//
// 🔴 A KEY ALONE DOES NOT DEDUPE. pulse.events is a ReplacingMergeTree ordered by
// (site_id, timestamp, id), and the server stamps each arrival with its own time, so a retry of a
// send that WAS stored (only its answer was lost) would be a second row with the same id and a
// later timestamp, which never merges. So the handler claims the key here, per site, when it mints
// the event id; a request that finds the claim repeats an event that was already answered, and it
// gets that answer again with nothing stored.
//
// ═══ WHEN A CLAIM IS GIVEN BACK ═══
//
// Only where the handler keeps nothing and answers an error that invites the retry: the session
// limit's 429, a full buffer's 503 and a failed write's 500 (Release). Every exit that answers 202
// keeps its claim, whether the event was stored, quarantined, deduplicated or excluded, so a
// repeat's answer never tells a caller which of those happened to the first send (the handler's
// answers are verdict-invariant on purpose; see the quarantine branch in internal/api/events.go).
//
// ═══ FAILURE ═══
//
// Redis failing must never cost an event. A claim that cannot be written is treated as a first
// send: the event is stored, which is what happened to every send before this package, and the
// worst case is the rare duplicate this package exists to remove. Every outcome is counted on
// pulse_ingest_send_once_total.
package sendonce

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/metrics"
)

const prefix = "pulse:sendonce:"

// TTL is how long an accepted key is remembered. The tracker stops retrying an event 30 minutes
// after its first send; the hour leaves room for a page frozen in the background, a send in flight
// at the end of the window, and a clock that stepped.
const TTL = time.Hour

// timeout bounds each Redis call, in the context and at the socket, as the refresh rule's do
// (internal/identityanchor/reload.go, reloadTimeout, explains why a context deadline alone does
// not bound a go-redis call). Every event with a key pays for the claim, so a stalled Redis costs
// each of them this much, not the shared client's seconds.
const timeout = 300 * time.Millisecond

// Guard claims and releases idempotency keys. A nil *Guard, and one built on a nil client, are
// usable and claim nothing: every send is then a first send, as before this package.
type Guard struct {
	rdb   *redis.Client
	bound time.Duration
}

// New returns a Guard over rdb with the production bound. rdb may be nil (Redis not configured).
func New(rdb *redis.Client) *Guard { return NewWithBound(rdb, timeout) }

// NewWithBound is New with the per-call bound chosen by the caller; tests that assert what was
// left in Redis give it seconds, so a slow test machine cannot turn the bound into a result.
func NewWithBound(rdb *redis.Client, bound time.Duration) *Guard {
	g := &Guard{bound: bound}
	if rdb != nil {
		g.rdb = rdb.WithTimeout(bound)
	}
	return g
}

func (g *Guard) enabled() bool { return g != nil && g.rdb != nil }

// Claim is what Guard.Claim found, and what Release needs to give it back.
type Claim struct {
	// Repeat is true when this site already accepted a send with this key within TTL: the
	// caller answers as it answered then and stores nothing.
	Repeat bool
	key    string
	token  string
}

// Claim records that a send carrying idempotencyKey is being answered for siteID. It reports a
// Repeat when the key is already held. The key is read as a UUID and claimed in its canonical
// spelling, so the same key in another case or form is the same claim; a key that is not a UUID
// (the handler never passes one) claims nothing.
//
// When the write's outcome is unknown (a timeout, a lost reply, a client that left mid-call), the
// Claim still carries this request's token: a SET past its bound can land, and Release then gives
// it back if this request keeps nothing.
func (g *Guard) Claim(ctx context.Context, siteID, idempotencyKey string) Claim {
	if !g.enabled() || siteID == "" {
		return Claim{}
	}
	id, err := uuid.Parse(idempotencyKey)
	if err != nil {
		return Claim{}
	}
	k := prefix + siteID + ":" + id.String()
	token := newToken()

	ctx, cancel := context.WithTimeout(ctx, g.bound)
	defer cancel()
	err = g.rdb.SetArgs(ctx, k, token, redis.SetArgs{Mode: "NX", TTL: TTL}).Err()
	switch {
	case err == nil:
		metrics.SendOnce.WithLabelValues("first").Inc()
	case errors.Is(err, redis.Nil):
		// NX refused: an earlier send with this key holds the claim.
		metrics.SendOnce.WithLabelValues("repeat").Inc()
		return Claim{Repeat: true}
	case errors.Is(err, context.Canceled):
		// The request ended first (the client went away): not Redis failing.
		metrics.SendOnce.WithLabelValues("aborted").Inc()
	default:
		// Not logged above debug: when Redis refuses writes, it refuses every send.
		metrics.SendOnce.WithLabelValues("error").Inc()
		slog.Debug("send once: claim failed; storing the send", "error", err)
	}
	return Claim{key: k, token: token}
}

// releaseScript deletes the claim only while it still holds this request's token, as the refresh
// rule's take-back does, so a release that comes late can never delete a later send's claim.
var releaseScript = redis.NewScript(`
if redis.call("get", KEYS[1]) == ARGV[1] then
	return redis.call("del", KEYS[1])
end
return 0
`)

// Release gives back a claim for an exit that keeps nothing and answers an error (429, 503, 500),
// so the retry that answer invites is stored. A Repeat, an empty Claim and a nil Guard are no-ops.
// Best effort and bounded like the claim; a failure is counted (`release_error`), since the key
// then answers the event's own retries as repeats until TTL, and that event is lost.
func (g *Guard) Release(ctx context.Context, c Claim) {
	if !g.enabled() || c.key == "" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, g.bound)
	defer cancel()
	if err := releaseScript.Run(ctx, g.rdb, []string{c.key}, c.token).Err(); err != nil {
		if !errors.Is(err, context.Canceled) {
			metrics.SendOnce.WithLabelValues("release_error").Inc()
			slog.Warn("send once: releasing a claim failed; its retries will be answered as repeats", "error", err)
		}
		return
	}
	metrics.SendOnce.WithLabelValues("released").Inc()
}

// newToken is this request's value for its claim. A failed read of the system's randomness leaves a
// fixed token, which only weakens Release's guard against a late release, never the claim itself.
func newToken() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "unreadable-rand"
	}
	return hex.EncodeToString(b[:])
}
