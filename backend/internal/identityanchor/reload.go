package identityanchor

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/metrics"
)

// ═══ THE REFRESH RULE, ON THE SERVER (PUL-37, 25-10-2026) ═══
//
// Until tracker 1.7.0 the browser kept its last pageview in sessionStorage
// (`ciphera_last_pv`) and skipped a pageview of the same path within five seconds of it,
// so a reload did not count twice. 1.7.0 keeps nothing in the browser, so the rule moves
// here, beside the anchor cache: both are the server's half of what a tab used to
// remember. They are written at different points on purpose: the anchor cache at the two
// persist points (it feeds identity inheritance, so it must describe a stored event), the
// refresh rule's record once per pageview, before anything decides what becomes of the
// event (RememberLoad), and taken back only where nothing was kept and no id answered.
//
// It applies only to a pageview that DECLARES itself a reload (the browser's own
// navigation type, sent by the tracker as `reload: true`). Two people behind one address
// with one browser build, opening the same page within five seconds, are therefore never
// merged into one view; a rule keyed on identity alone would do exactly that. The window
// runs from the original pageview and a deduplicated reload does not extend it, as the
// browser rule's did.
//
// Redis holds a hash of (site, session, path) for five seconds, never the path itself.
//
// ⚠️ Per visitor and page, not per tab, which sessionStorage was: a reload in a second tab
// within five seconds of the first tab loading the same page is folded into the first
// tab's pageview, and its engagement reports against that id. Data quality only, and rare.

const reloadPrefix = "pulse:reload:"

// ReloadWindow is how long after a pageview a declared reload of the same page, by the
// same visitor, is still that pageview.
const ReloadWindow = 5 * time.Second

// reloadTimeout bounds each of the rule's Redis calls, the read and the write, in the
// context AND at the socket (Cache.guard): past it, a declared reload is stored (fail
// open) and a load goes unremembered.
//
// 🔴 A context deadline alone does not bound a go-redis call. Unless the client enables
// ContextTimeoutEnabled, which the estate's shared client does not, the deadline applies
// only to the caller's wait for a pooled connection, never to the socket read and write: a
// Redis that accepts the connection and never answers held a pageview for the client's
// 3 s ReadTimeout whatever the context said (measured 25-10-2026). Two limits remain,
// measured in review: a TLS dial does not take the context at all (the caller stops
// waiting at the deadline; the dial runs on to DialTimeout in the background), and a
// reply that arrives just inside the socket timeout is not cut short, so one call is
// about 300 ms when Redis is stalled but can reach two to four round trips of up to
// 300 ms each on a new connection (handshake commands) against a slow Redis.
const reloadTimeout = 300 * time.Millisecond

func reloadKey(siteID, sessionID, path string) string {
	h := sha256.New()
	var n [4]byte
	for _, f := range []string{siteID, sessionID, path} {
		binary.BigEndian.PutUint32(n[:], uint32(len(f)))
		h.Write(n[:])
		h.Write([]byte(f))
	}
	return reloadPrefix + hex.EncodeToString(h.Sum(nil))[:32]
}

// RememberLoad records that a pageview of path is being answered with eventID, so that a
// declared reload of it by the same visitor within ReloadWindow is answered with that id.
// It reports whether the record may now be this load's, and so whether a take-back
// (ForgetLoad) is owed: true when the write succeeded AND when its outcome is unknown (a
// timeout, a lost reply, a client that left mid-call; a SET past its bound can still land),
// false only when another load holds the record (NX refused) or the cache is off.
// ForgetLoad deletes only a record that holds this load's id, so a take-back after a write
// that never landed deletes nothing.
//
// 🔴 CALL IT ONCE, BEFORE ANYTHING DECIDES WHAT BECOMES OF THE EVENT (the ingest handler
// does, right after minting the id), never at the exits. Written only where the event was
// stored, the reload's answer told a caller whether the first pageview was kept or
// quarantined: a free oracle on the pre-storage verdict, which the handler's uniform
// responses exist to deny. Written at each exit, the moment it landed still depended on
// the verdict's path, so a reload overlapping the first load hit or missed by verdict.
// Unlike Put, which feeds identity inheritance and so must only ever describe a stored
// event, this records an answer, not an event.
//
// SET NX, so the window runs from the first load of the page and a later one never
// stretches it. Best effort: a failed write means a reload inside the window is counted,
// which is what a browser without the old rule always did. A failed write is counted
// (`write_error`), not logged above debug: when Redis refuses writes it fails on every
// pageview.
func (c *Cache) RememberLoad(ctx context.Context, siteID, sessionID, path, eventID string) bool {
	if !c.enabled() || eventID == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, c.bound)
	defer cancel()
	err := c.guard.SetArgs(ctx, reloadKey(siteID, sessionID, path), eventID,
		redis.SetArgs{Mode: "NX", TTL: ReloadWindow}).Err()
	switch {
	case err == nil:
	case errors.Is(err, redis.Nil):
		// A load inside the window already holds the record: it keeps it.
		return false
	case errors.Is(err, context.Canceled):
		// The request ended first (the client went away): not Redis failing.
	default:
		metrics.ReloadGuard.WithLabelValues("write_error").Inc()
		slog.Debug("reload guard: write failed", "error", err)
	}
	return true
}

// forgetScript deletes the record only while it still holds the caller's id, as the
// distributed lock's release does: a load whose exit came after its window ran out must
// not take back the record a newer load of the page has written since.
var forgetScript = redis.NewScript(`
if redis.call("get", KEYS[1]) == ARGV[1] then
	return redis.call("del", KEYS[1])
end
return 0
`)

// ForgetLoad takes back the record RememberLoad wrote for eventID, for an exit that answers
// without an id and keeps nothing (a rate limit, a full buffer, a failed write), so a reload
// of that page is stored rather than folded into a pageview nobody kept. Only for a record
// this request wrote: a load already in the window owns the record and keeps it (the
// handler calls this only when RememberLoad reported a possible write), and a record that
// holds another id by now is left alone. Best effort, bounded like the write; a failure is
// counted (`forget_error`), since the record then folds a reload into a pageview nobody kept
// for the rest of its five seconds.
func (c *Cache) ForgetLoad(ctx context.Context, siteID, sessionID, path, eventID string) {
	if !c.enabled() || eventID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, c.bound)
	defer cancel()
	err := forgetScript.Run(ctx, c.guard, []string{reloadKey(siteID, sessionID, path)}, eventID).Err()
	if err != nil && !errors.Is(err, context.Canceled) {
		metrics.ReloadGuard.WithLabelValues("forget_error").Inc()
		slog.Debug("reload guard: taking back a load failed", "error", err)
	}
}

// ReloadOf returns the id of the pageview a declared reload repeats: the same visitor's
// load of the same path on the same site under ReloadWindow ago. ("", false) when there
// is none, and when Redis fails (counted `error`): the reload is then stored, because a
// guard that cannot tell must never drop a pageview.
func (c *Cache) ReloadOf(ctx context.Context, siteID, sessionID, path string) (string, bool) {
	if !c.enabled() {
		return "", false
	}
	ctx, cancel := context.WithTimeout(ctx, c.bound)
	defer cancel()
	id, err := c.guard.Get(ctx, reloadKey(siteID, sessionID, path)).Result()
	switch {
	case err == nil && id != "":
		metrics.ReloadGuard.WithLabelValues("deduped").Inc()
		return id, true
	case err == nil, errors.Is(err, redis.Nil):
		metrics.ReloadGuard.WithLabelValues("passed").Inc()
	case errors.Is(err, context.Canceled):
		// The request ended before the read did: the client is gone, Redis is not at fault.
		metrics.ReloadGuard.WithLabelValues("aborted").Inc()
	default:
		metrics.ReloadGuard.WithLabelValues("error").Inc()
		slog.Warn("reload guard: read failed; storing the reload", "error", err)
	}
	return "", false
}
