package privacy

import "github.com/redis/go-redis/extra/redisotel/v9"

// * RedisTracingOptions is how every traced Redis client in this service is instrumented:
// * cmd/server/main.go installs them through tracing.InstrumentRedis, which applies these last
// * (one definition; tracing imports privacy, so privacy cannot call tracing).
// *
// * 🔴 db.statement is OFF. redisotel's default records the whole command — keys AND
// * arguments — as a span attribute, and a trace is a log sink: Tempo keeps it 14 days.
// * This service's Redis keys carry per-caller identifiers (HashIdentifier pseudonyms of
// * client IPs in the rate limiters, user ids, session hashes), which the exporter's
// * redaction cannot see, because it strips attributes by NAME and db.statement is a
// * legitimate name (SEC-13). A span keeps the command as its name (evalsha, get, …),
// * which is all a trace needs. TestRedisSpansCarryNoCommandArguments pins it, through the same
// * tracing.InstrumentRedis main.go calls.
func RedisTracingOptions() []redisotel.TracingOption {
	return []redisotel.TracingOption{redisotel.WithDBStatement(false)}
}
