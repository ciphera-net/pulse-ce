package daystate

import (
	"regexp"
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
)

// heldSessionsCH matches database.HeldSessionsExcludedCH's rendering, whatever its qualifier and
// scope, so a test can strip it and compare what is left.
var heldSessionsCH = regexp.MustCompile(` AND \([a-z.]*site_id, [a-z.]*session_id\) NOT IN \(SELECT site_id, session_id FROM pulse\.conviction_holds FINAL WHERE _deleted = 0 AND site_id (?:= \{[a-z_]+:UUID\}|IN \{[a-z_]+:Array\(UUID\)\})\)`)

// perRowMarkCH matches database.MarkedRowsExcludedCH's rendering under CERBERUS_HOLDS_VISIBILITY=off.
var perRowMarkCH = regexp.MustCompile(` AND [a-z.]*cerberus_verdict_id IS NULL`)

// TestDefHashMovesWithHoldsVisibility pins the per-day state's half of the Phase 3 read switch
// (design 09-10-2026-phase3-conviction-holds-design.md §6.1). The build SQL composes the
// held-session anti-join only under CERBERUS_HOLDS_VISIBILITY=on, so the two modes are two
// definitions and DefHash must move with the mode: a deploy or a rollback that changes it makes
// every day built under the other mode ineligible (def_hash_mismatch, served by the raw build) until
// pulse-daystate rebuilds it — which is what replaces the design's one-shot dirty-marking of the
// mixed sessions' buckets.
//
// Since Phase 4 §4A.15 the modes differ by the conviction filter itself: on, the anti-join alone; off,
// the per-row mark alone (the pre-switch statement byte for byte, so the off hash is unchanged).
//
// Mutation: compute DefHash once per process, not per mode (the pre-switch sync.Once) — the two
// hashes come back equal and a day built without the anti-join would be served as current.
func TestDefHashMovesWithHoldsVisibility(t *testing.T) {
	if !database.HoldsVisibility() {
		t.Fatal("the process default must hide held sessions (CERBERUS_HOLDS_VISIBILITY unset)")
	}
	on := DefHash()
	onPrints := sqlFingerprints()
	database.SetHoldsVisibility(false)
	t.Cleanup(func() { database.SetHoldsVisibility(true) })
	off := DefHash()
	offPrints := sqlFingerprints()
	database.SetHoldsVisibility(true)
	if again := DefHash(); again != on {
		t.Fatalf("DefHash under the same mode changed: %s then %s", on, again)
	}

	if on == off {
		t.Fatal("DefHash is the same with and without the held-session anti-join: a day built under one mode would be served under the other")
	}
	withFragment := 0
	for i := range onPrints {
		if strings.Contains(offPrints[i], "conviction_holds") {
			t.Errorf("fingerprint %d renders the anti-join with CERBERUS_HOLDS_VISIBILITY=off", i)
		}
		if strings.Contains(onPrints[i], "conviction_holds") {
			withFragment++
		}
		if strings.Contains(onPrints[i], "cerberus_verdict_id IS NULL") {
			t.Errorf("fingerprint %d filters on the per-row mark by default: the held set is the only conviction record (Phase 4 §4A.15)", i)
		}
		if stripped := heldSessionsCH.ReplaceAllString(onPrints[i], ""); stripped != perRowMarkCH.ReplaceAllString(offPrints[i], "") {
			t.Errorf("fingerprint %d differs between the modes by more than the conviction filter", i)
		}
	}
	// buildMarksSQL (every ds_* table's input) and InsertVisitSQL ×2 tiers (through
	// VisitRollupDaySelectCH) carry it; CrossingCountsSQL and EstimateRowCount are not fingerprints.
	if withFragment < 3 {
		t.Errorf("only %d fingerprint(s) carry the anti-join; the marks build and both ds_visit inserts must", withFragment)
	}
}
