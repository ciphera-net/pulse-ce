package daystate

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// Tier selects which of the two physical copies of each ds_* table (schema.sql's own doc
// comment, "Two tiers") a build writes into / a merge reads from. The decision of WHICH tier a
// given day belongs to, and the GC that moves a day from Settling to Settled once it ages out of
// the horizon, is the scheduler's job (outside this package) — Tier only carries the table-name
// mechanics, not the policy.
type Tier int

const (
	// Settled is the month-partitioned, default tier — a day whose engagement window and appeal
	// bound have both closed.
	Settled Tier = iota
	// Settling is the build-hour-partitioned tier for days still inside the settling horizon
	// (today, yesterday, the day before).
	Settling
)

func (t Tier) String() string {
	if t == Settling {
		return "settling"
	}
	return "settled"
}

// SettlingHorizon is how old a site-local day may be and still count as "settling" — engagement
// finality is 24h (engagement_window.go) plus the 26h appeal bound a Cerberus restore can act
// within (quarantine.go), rounded up: a day's last wall-clock instant can still receive a
// legitimate late mutation up to 24h+26h = 50h after that instant. Exported so a scheduler (not
// this package) can use the identical constant rather than re-deriving it.
const SettlingHorizon = 50 * time.Hour

// IsSettling reports whether day (a site-local calendar day, its own midnight in loc) is still
// inside the settling horizon at instant now. A day settles once `now` is more than
// SettlingHorizon past that day's OWN end (its next midnight) — so "today" and "yesterday" are
// always settling, and "the day before yesterday" settles exactly SettlingHorizon after it ends.
func IsSettling(day time.Time, loc *time.Location, now time.Time) bool {
	dayEnd := time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, loc).AddDate(0, 0, 1)
	return now.Before(dayEnd.Add(SettlingHorizon))
}

// tableNames is every ds_* table this package owns, EXCLUDING ds_dirty (which has no tier — it
// is pulse-cdc's flat marker log, read the same way regardless of which tier a day is in).
var tableNames = []string{"ds_meta", "ds_total", "ds_bucket", "ds_dim", "ds_path", "ds_page", "ds_campaign", "ds_goal", "ds_visit", "ds_visitor_set"}

// untieredTableNames is every ds_* table schema.sql creates WITHOUT a settling twin: ds_dirty,
// pulse-cdc's marker log (tableNames' own comment). Kept next to tableNames so that the two lists
// together are the whole registry: PhysicalTables, and the test that pins it to schema.sql.
var untieredTableNames = []string{"ds_dirty"}

// LogicalTables returns a copy of tableNames: every tiered ds_* table, by logical name.
func LogicalTables() []string { return append([]string(nil), tableNames...) }

// PhysicalTables returns every table schema.sql creates: each logical table in both tiers, then
// the untiered ones. Every one of them is keyed by site_id first, so one site's rows can be found
// and removed in all of them by the sorting-key prefix — which is what the orphan-site collector
// (daystatebuilder/orphans.go) does for a site Postgres no longer has.
// TestPhysicalTablesAreEveryTableTheSchemaCreates fails when schema.sql gains a table that is not
// on this list, or one whose ORDER BY does not start with site_id.
func PhysicalTables() []string {
	out := make([]string, 0, 2*len(tableNames)+len(untieredTableNames))
	for _, n := range tableNames {
		out = append(out, TableName(n, Settled), TableName(n, Settling))
	}
	return append(out, untieredTableNames...)
}

// TableName returns the tier-qualified physical table name for a logical name in tableNames
// (e.g. TableName("ds_dim", Settling) == "ds_dim_settling"). Panics on a name outside that fixed
// set — a programming error (a typo'd table name), never request input, so a hard failure here
// beats silently generating SQL against a table that was never created by schema.sql.
func TableName(logical string, tier Tier) string {
	found := false
	for _, n := range tableNames {
		if n == logical {
			found = true
			break
		}
	}
	if !found {
		panic(fmt.Sprintf("daystate: unknown table %q", logical))
	}
	if tier == Settling {
		return logical + "_settling"
	}
	return logical
}

// generationCounter guarantees NewGeneration never returns the same value twice within one
// process even under a burst of calls inside the same wall-clock microsecond (two chunks of the
// same small-site sweep built back to back, measured possible on a fast host) — ReplacingMergeTree
// ordered on `generation` needs a strictly increasing value per table to mean anything, and two
// builds sharing one is silently indistinguishable to the engine (and to a reader comparing against
// ds_meta.generation, since `argMax`-less equality is what every merge statement in merge.go uses).
var generationCounter struct {
	mu   sync.Mutex
	last uint64
}

// NewGeneration returns a fresh, strictly-increasing build id: microseconds since the Unix
// epoch, bumped by one if that collides with (or runs behind) the last one this process handed
// out. It is NOT the watermark LSN (design §4.1: "generation is a unique build id, not the LSN,
// because a rebuild for a timezone or definition change can happen at an unchanged watermark") —
// callers that need the LSN a build was taken at store it separately in ds_meta.built_lsn.
func NewGeneration() uint64 {
	generationCounter.mu.Lock()
	defer generationCounter.mu.Unlock()
	now := uint64(time.Now().UnixMicro())
	if now <= generationCounter.last {
		now = generationCounter.last + 1
	}
	generationCounter.last = now
	return now
}

// DefHash is a hash of every SQL text this package's build and read paths depend on: the
// embedded schema (a column added/removed/retyped there is exactly as much "the stored state no
// longer matches" as a changed query), the day-scoped setup-stage templates (build_sql.go), the
// per-table INSERT ... SELECT templates, and the merge-side SQL templates (merge.go) — composed
// via sqlFingerprints() below (buildSQLFingerprints concatenated with mergeSQLFingerprints,
// position-stable so reordering two independent template functions never changes the hash).
// Design §4.4: "it changes automatically, so nobody has to remember to bump a version" — any one
// of this package's own generator functions changing its emitted text changes DefHash with no
// separate version constant to remember to bump. The templates are pure functions of no request
// input, so the value is cached — once per CERBERUS_HOLDS_VISIBILITY mode
// (database.HoldsVisibility): the build SQL composes the held-session anti-join only when that mode
// is on, so the two modes are two definitions with two hashes, and flipping the mode makes every
// day built under the other one ineligible (def_hash_mismatch) until it is rebuilt. Without the
// per-mode key, a process that changed mode after its first DefHash call would stamp and accept
// days under a hash that no longer described its SQL.
var defHashByMode struct {
	sync.Mutex
	val map[bool]string
}

func DefHash() string {
	mode := database.HoldsVisibility()
	defHashByMode.Lock()
	defer defHashByMode.Unlock()
	if v, ok := defHashByMode.val[mode]; ok {
		return v
	}
	h := sha256.New()
	h.Write([]byte(Schema()))
	h.Write([]byte{0})
	for _, f := range sqlFingerprints() {
		h.Write([]byte(f))
		h.Write([]byte{0})
	}
	if defHashByMode.val == nil {
		defHashByMode.val = map[bool]string{}
	}
	defHashByMode.val[mode] = hex.EncodeToString(h.Sum(nil))
	return defHashByMode.val[mode]
}

// sqlFingerprints returns every fixed (parameter-free) SQL template this package's build and
// merge paths compose, in a stable order — build_sql.go's and merge.go's own template functions
// append to this list via init(), so DefHash never has to be told by hand what changed.
var sqlFingerprintFuncs []func() string

func registerFingerprint(f func() string) { sqlFingerprintFuncs = append(sqlFingerprintFuncs, f) }

func sqlFingerprints() []string {
	out := make([]string, len(sqlFingerprintFuncs))
	for i, f := range sqlFingerprintFuncs {
		out[i] = f()
	}
	return out
}

// DateStrings renders a slice of site-local-midnight time.Time values as the ISO date strings
// (`YYYY-MM-DD`, each one's own wall-clock Y/M/D — never `.UTC()` first, which can shift the
// calendar date when the site's offset is non-zero) that every `{days:Array(Date)}` parameter in
// this package's SQL expects: build.go's own doc comment on BuildChunk explains why a
// `[]time.Time` array parameter is unusable here. Every caller that binds `{days:Array(Date)}` —
// the builder and every merge-side caller alike — uses this one conversion, so the binding
// convention cannot drift between the write and read sides.
func DateStrings(days []time.Time) []string {
	out := make([]string, len(days))
	for i, d := range days {
		out[i] = d.Format("2006-01-02")
	}
	return out
}

// quoteList renders a Go string slice as a ClickHouse array-of-string literal, e.g.
// ('a','b','c') — used for IN(...) lists built from a fixed, internal set (dimension keys, path
// kinds), never from request input (which always travels as a bound parameter elsewhere in this
// package).
func quoteList(vals []string) string {
	parts := make([]string, len(vals))
	for i, v := range vals {
		parts[i] = "'" + strings.ReplaceAll(v, "'", "''") + "'"
	}
	return strings.Join(parts, ", ")
}
