//go:build !community

package api

import (
	"context"
	"net/http"
	"strings"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/spool"
	"github.com/gin-gonic/gin"
)

// ReplayIngest returns what the edge spool's replay hands each kept request to (internal/spool, PUL-87): the SAME
// ingest handler instances the live routes serve, behind a private engine that nothing listens on. So there is no
// route and no secret to guard, and a replayed event meets exactly the live validation, Cerberus and per-site limits.
//
// What differs is carried by the replay marker (spool.WithReplay), which only this process can attach:
//   - no address: getClientIP answers "" (the spool never kept one, ruling R9);
//   - identity hashes the event's own key in the address's place, so each event without an anchor is its own visitor
//     (one shared empty address would put every replayed event of a browser on one session, which the session limit
//     and the same-session dedup would then drop), and an anchored one inherits its replayed pageview's session;
//   - the datacenter check is not made, and is_datacenter stays NULL rather than claiming "not a datacenter";
//   - the event is stored at the edge's receive time (spool.EventTime: never after now, never more than a day before).
//
// The private engine carries only the middleware the handlers read (the request id and the read snapshot) and the
// panic recovery every engine uses (RecoveryMiddleware, which never logs a request): no CORS, no IP middleware and no
// per-address `ingestion` limiter, which would put every replayed request in the one bucket of the empty address.
func ReplayIngest(events, engagement gin.HandlerFunc) spool.Ingest {
	engine := gin.New()
	engine.Use(RecoveryMiddleware(), RequestIDMiddleware(), ReadSnapshotMiddleware())
	engine.POST(spool.PathEvents, events)
	engine.POST(spool.PathEngagement, engagement)
	return func(ctx context.Context, rec spool.Record) int {
		req, err := http.NewRequestWithContext(spool.WithReplay(ctx, spool.Replay{ReceivedAt: rec.ReceivedAt}),
			http.MethodPost, "http://spool-replay.invalid"+rec.Path, strings.NewReader(rec.Body))
		if err != nil {
			return http.StatusBadRequest
		}
		for k, v := range rec.Headers {
			req.Header.Set(k, v)
		}
		w := &statusWriter{}
		engine.ServeHTTP(w, req)
		if w.status == 0 {
			return http.StatusOK
		}
		return w.status
	}
}

// statusWriter keeps only the status: the replay acts on the answer's code, never its body.
type statusWriter struct {
	header http.Header
	status int
}

func (w *statusWriter) Header() http.Header {
	if w.header == nil {
		w.header = http.Header{}
	}
	return w.header
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return len(b), nil
}

func (w *statusWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}

// isReplay reports whether the request is one the spool's replay handed in.
func isReplay(c *gin.Context) bool {
	_, ok := spool.ReplayOf(c.Request.Context())
	return ok
}

// identityAddress is what identity hashes in the address's place: the address itself, or for a replayed event (which
// has none) a per-event stand-in from its own key, so two replayed events never share a session by accident.
func identityAddress(c *gin.Context, idempotencyKey string) string {
	if !isReplay(c) {
		return getClientIP(c)
	}
	if k := strings.ToLower(strings.TrimSpace(idempotencyKey)); k != "" {
		return "spool:" + k
	}
	// * The standby gives every event a key, so this is a record from something else; still never shared.
	return "spool:" + database.NewEventID()
}

// eventTime is when the event is stored as having happened: now, or a replayed event's edge receive time.
func eventTime(c *gin.Context, now time.Time) time.Time {
	if r, ok := spool.ReplayOf(c.Request.Context()); ok {
		return spool.EventTime(r.ReceivedAt, now)
	}
	return now
}
