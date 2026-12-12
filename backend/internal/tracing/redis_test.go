package tracing

import (
	"context"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/extra/redisotel/v9"
	"github.com/redis/go-redis/v9"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/identityanchor"
	"github.com/ciphera/pulse-backend/internal/identitykey"
)

// TestNoSpanCarriesTheSealedValue: under a sampled ingest request, a pod's first request of
// a site-day stores the sealed day key, the refresh rule remembers a load and the anchor
// cache stores a pageview's session id. Instrumented by InstrumentRedis, the call main.go
// makes, no span records a command's arguments, so none of the three reaches a trace. The
// control, under the library's default, shows the recorder sees arguments on the shared
// client (the anchor cache's session id), so the pass is not a blind recorder. ⚠️ The sealed value never
// reaches a span in either arm today: the day-key store and the refresh rule call Redis
// through WithTimeout clones, which go-redis v9.18 builds without the parent's hooks, so
// those calls make no span at all. The production options are what keeps the sealed value
// out of a trace if a later go-redis copies hooks onto clones.
func TestNoSpanCarriesTheSealedValue(t *testing.T) {
	for _, tc := range []struct {
		name       string
		instrument func(redis.UniversalClient, ...redisotel.TracingOption) error
		control    bool
	}{
		{name: "production: InstrumentRedis", instrument: InstrumentRedis},
		{name: "production, with a caller asking for statements: the privacy options still win", instrument: func(rdb redis.UniversalClient, opts ...redisotel.TracingOption) error {
			return InstrumentRedis(rdb, append(opts, redisotel.WithDBStatement(true))...)
		}},
		{name: "control: the library's default records arguments", instrument: redisotel.InstrumentTracing, control: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sr := tracetest.NewSpanRecorder()
			tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
			m := miniredis.RunT(t)
			rdb := redis.NewClient(&redis.Options{Addr: m.Addr()})
			t.Cleanup(func() { _ = rdb.Close() })
			// As main.go does: the shared client is instrumented first, and the stores are
			// built on it afterwards.
			if err := tc.instrument(rdb, redisotel.WithTracerProvider(tp)); err != nil {
				t.Fatal(err)
			}
			ctx, request := tp.Tracer("test").Start(context.Background(), "POST /api/v1/events")
			identitykey.New(rdb, []byte("trace-test-hmac-key-0123456789abcdef")).
				Hash(ctx, "site-1", time.Now().UTC(), "example.com", "203.0.113.9", "UA")
			const eventID, sessionID = "0192f0c4-7a3e-7b1c-9d2e-5f6a7b8c9d0e", "5f23add5c0ffee0123456789abcdef01"
			anchors := identityanchor.New(rdb)
			anchors.RememberLoad(ctx, "site-1", sessionID, "/pricing", eventID)
			anchors.Put(ctx, &database.Event{ID: eventID, SiteID: "site-1", SessionID: sessionID, EventName: "pageview", Timestamp: time.Now()})
			request.End()

			secrets := []string{eventID, sessionID}
			for _, k := range m.Keys() {
				if strings.HasPrefix(k, "pulse:idkey:") {
					v, err := m.Get(k)
					if err != nil {
						t.Fatal(err)
					}
					secrets = append(secrets, v, hex.EncodeToString([]byte(v)))
				}
			}
			if len(secrets) != 4 {
				t.Fatalf("setup: Redis holds no day key (%v)", m.Keys())
			}

			redisSpans, statements, seen := 0, 0, map[string]bool{}
			for _, s := range sr.Ended() {
				if s.SpanContext().SpanID() == request.SpanContext().SpanID() {
					continue
				}
				redisSpans++
				for _, a := range s.Attributes() {
					if string(a.Key) == "db.statement" {
						statements++
					}
					for _, secret := range secrets {
						if strings.Contains(a.Value.Emit(), secret) {
							seen[secret] = true
						}
					}
				}
			}
			if redisSpans == 0 {
				t.Fatal("no Redis span was recorded: the assertions below would prove nothing")
			}
			if tc.control {
				if statements == 0 || !seen[sessionID] {
					t.Fatalf("control: %d statements, session id seen=%v; the recorder cannot see arguments", statements, seen[sessionID])
				}
				return
			}
			if statements != 0 || len(seen) != 0 {
				t.Fatalf("%d span(s) record a statement, and %d secret(s) reached a span attribute", statements, len(seen))
			}
		})
	}
}
