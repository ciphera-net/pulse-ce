package config

import "fmt"

// CHReadMode is the three-state per-surface ClickHouse-read flag (PULSE-236 Track F1, plan doc
// an internal note §2 F1): CH_READ_<SURFACE>=off|
// shadow|on, strict-parsed exactly like DashboardEngine's own "postgres"|"shadow"|"clickhouse"
// switch in Load() below. Surface names are open-ended — new surfaces are migrated one at a
// time over many later tracks (§3) — so, unlike DashboardEngine, no CH_READ_<SURFACE> env var
// is read inside Load() itself; ParseCHReadMode is the reusable strict-parse function every
// later caller (internal/analytics/chread.ResolveSurfaceMode, and any test) uses on its own
// CH_READ_<SURFACE> value, so every surface's flag is validated the SAME way regardless of when
// or where it is introduced.
type CHReadMode string

const (
	// CHReadOff is the default for a surface whose CH_READ_<SURFACE> was never set, and for one
	// explicitly set to "off": the leaf-side router (internal/database's routeRead) calls
	// straight through to the Postgres leaf, exactly as before Track F1 existed. NON-NEGOTIABLE:
	// every new per-surface flag defaults to this.
	CHReadOff CHReadMode = "off"
	// CHReadShadow serves the Postgres leaf (unchanged) and additionally attempts the
	// ClickHouse arm off the served response, purely for measurement — never affects what the
	// caller receives.
	CHReadShadow CHReadMode = "shadow"
	// CHReadOn serves the ClickHouse arm when it succeeds, falling back to the Postgres leaf
	// (fail-open, counted, no second ClickHouse attempt) when it does not.
	CHReadOn CHReadMode = "on"
)

// ParseCHReadMode strict-parses one CH_READ_<SURFACE> (or, via chread's own global kill switch
// plumbing, a value destined for the SAME three-state enum) value: raw must be exactly "off",
// "shadow" or "on", or the empty string. Empty — the env var was never set — returns
// (CHReadOff, nil): the same "unset behaves exactly like today" contract DashboardEngine's own
// getEnv("DASHBOARD_ENGINE", "postgres") gives via its default argument, expressed here as a
// return value instead because CH_READ_<SURFACE> has no single Load()-time getEnv call to
// default. Anything else — a typo, "Off", "1", "true" — is a caller-visible error, never a
// silent fallback to off: a misconfigured surface flag must be visible at the point it is
// resolved (chread.ResolveSurfaceMode wraps this error with the env var's own name), the same
// "a typo must stop startup, never silently mean the loosest reading" discipline
// RollupWriterEnabled and DashboardEngine already apply to their own flags.
//
// In the Community Edition empty means CHReadOn: its analytics live in ClickHouse from the first event, so every
// surface reads there (community.go), and a set CH_READ_<SURFACE> has already stopped the boot.
func ParseCHReadMode(raw string) (CHReadMode, error) {
	switch CHReadMode(raw) {
	case "":
		return CHReadMode(editionDefault(string(CHReadOff), string(CHReadOn))), nil
	case CHReadOff, CHReadShadow, CHReadOn:
		return CHReadMode(raw), nil
	default:
		return "", fmt.Errorf("must be exactly %q, %q, %q or empty, got %q",
			CHReadOff, CHReadShadow, CHReadOn, raw)
	}
}

// ParseCHReads strict-parses CH_READS, the ClickHouse read router's global kill switch
// (Config.CHReadsEnabled): exactly "on" or "off", and empty (unset) means the default "on".
// Anything else is an error, never a silent reading. Load uses it, and so does any other process
// that routes reads through the same router (cmd/recompute-daily-stats), so the two can never read
// the same environment differently.
func ParseCHReads(raw string) (enabled bool, err error) {
	switch raw {
	case "", "on":
		return true, nil
	case "off":
		return false, nil
	default:
		return false, fmt.Errorf("FATAL: CH_READS must be exactly %q or %q, got %q", "on", "off", raw)
	}
}
