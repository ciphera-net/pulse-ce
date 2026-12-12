package tracing

import (
	"slices"

	"github.com/redis/go-redis/extra/redisotel/v9"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/privacy"
)

// InstrumentRedis is how pulse-backend instruments its shared Redis client (cmd/server/main.go),
// and the one function TestNoSpanCarriesTheSealedValue and TestRedisSpansCarryNoCommandArguments
// call, so the tests pin what main installs. extra is for a test's own tracer provider; the
// privacy options go last, so nothing passed in can turn the statements back on.
//
// 🔴 NO COMMAND ARGUMENTS IN SPANS (PUL-37, 25-10-2026). redisotel records every command
// with its arguments as db.statement unless told not to, and a Redis call made under a
// sampled request is exported with it. What that put in Tempo, where traces live 14 days:
// the sealed site-day identity keys (internal/identitykey), which open under HMAC_KEY, so
// a trace outlived the key it carried and undid "deleted when the day ends"; and, before
// that, the rate-limit keys that embed an IP hash, the refresh rule's keys and the
// stream-ticket nonces. A span keeps the command's name, duration and error, which is all
// a trace has ever been read for.
//
// (The identity-key store and the refresh rule talk to Redis through rdb.WithTimeout
// clones, which go-redis v9.18 builds without the hooks, so their calls make no spans
// today. That is the library's behaviour, not this package's guarantee: these options
// are what keeps a sealed key out of a trace if a later go-redis copies hooks across.)
//
// The options are privacy.RedisTracingOptions (SEC-13, the same fix for the rate limiters'
// IP pseudonyms), defined once: this package imports privacy and never the reverse.
func InstrumentRedis(rdb redis.UniversalClient, extra ...redisotel.TracingOption) error {
	return redisotel.InstrumentTracing(rdb, slices.Concat(extra, privacy.RedisTracingOptions())...)
}
