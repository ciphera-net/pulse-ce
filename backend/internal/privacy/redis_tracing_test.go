package privacy_test

import (
	"context"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/extra/redisotel/v9"
	"github.com/redis/go-redis/v9"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/ciphera/pulse-backend/internal/privacy"
	"github.com/ciphera/pulse-backend/internal/tracing"
)

// * SEC-13: a Redis span must not carry the command's keys or arguments. Both redisotel
// * paths are exercised: single commands and pipelines are recorded by different code. The
// * client is instrumented by tracing.InstrumentRedis, the call main.go makes, so this pins what
// * production installs and not only what this package returns.
func TestRedisSpansCarryNoCommandArguments(t *testing.T) {
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })

	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	if err := tracing.InstrumentRedis(rdb, redisotel.WithTracerProvider(tp)); err != nil {
		t.Fatalf("instrument: %v", err)
	}

	ctx := context.Background()
	key := "pulse:ratelimit:strict:ip:" + privacy.HashIdentifier("203.0.113.7") + ":/api/v1/auth"
	const arg = "sentinel-argument-value"
	if err := rdb.Set(ctx, key, arg, 0).Err(); err != nil {
		t.Fatalf("set: %v", err)
	}
	script := redis.NewScript(`return redis.call("INCR", KEYS[1])`)
	if err := script.Run(ctx, rdb, []string{key + ":script"}, arg).Err(); err != nil {
		t.Fatalf("script: %v", err)
	}
	if _, err := rdb.Pipelined(ctx, func(p redis.Pipeliner) error {
		p.Get(ctx, key)
		p.Incr(ctx, key+":pipe")
		return nil
	}); err != nil {
		t.Fatalf("pipeline: %v", err)
	}

	spans := rec.Ended()
	if len(spans) < 3 {
		t.Fatalf("recorded %d spans, want at least 3: without them this test proves nothing", len(spans))
	}
	for _, s := range spans {
		for _, a := range s.Attributes() {
			v := a.Value.Emit()
			if a.Key == "db.statement" || a.Key == "db.query.text" ||
				strings.Contains(v, "pulse:ratelimit:") || strings.Contains(v, arg) {
				t.Errorf("span %q carries the command in %s=%q", s.Name(), a.Key, v)
			}
		}
	}
}
