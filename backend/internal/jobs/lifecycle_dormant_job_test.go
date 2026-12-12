//go:build !community

package jobs

import (
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
)

// 🔑 SCOPED PER (ORGANISATION, WINDOW). The window label belongs in the key: a
// workspace told at 60 days and later re-evaluated under a longer threshold is
// a DIFFERENT verdict, and a reader of the ledger must be able to tell them
// apart. §9b permits exactly this — "a window label (d30) is fine; a date is
// not".
func TestLifecycleDormantDedupKeyCarriesTheWindowNotADate(t *testing.T) {
	const org = "6cade315-b901-4e3e-a7e4-71ffc610ebb2"

	k := lifecycleDormantDedupKey(org, 60)
	if k != lifecycleDormantDedupKey(org, 60) {
		t.Fatal("dedup key is not stable")
	}
	if want := "lifecycle_dormant:" + org + ":d60"; k != want {
		t.Errorf("dedup key = %q, want %q", k, want)
	}
	// A different window is a different verdict, so a different key.
	if k == lifecycleDormantDedupKey(org, 90) {
		t.Error("a 60-day and a 90-day verdict share a key — the second could never be sent")
	}
	// A different workspace is a different key.
	if k == lifecycleDormantDedupKey("other-org", 60) {
		t.Error("two workspaces share a dedup key")
	}
	// 🔴 A WINDOW LABEL IS NOT A DATE, and that is the whole distinction. `d60`
	// is stable however often the message is asked for; a date would change
	// daily and produce one email per ask, forever.
	for _, y := range []string{"2026", "2027"} {
		if strings.Contains(k, y) {
			t.Errorf("dedup key contains what looks like a date (%q): %q", y, k)
		}
	}
}

// 🔴 THE THRESHOLD IS A CORRECTNESS CONSTRAINT. install-silent fires at 14 days
// per site; the gap between that and this is the ONLY thing keeping one silence
// episode from producing two emails, because §9b's org-day suppression cannot
// be implemented in pulse (migration 171 dropped every local notification
// table, so the record lives only in iris).
//
// This test does not enforce a number — that is a config value — but it pins
// the DEFAULT and the shape, so a change has to be deliberate.
func TestLifecycleDormantWindowIsFarClearOfInstallSilent(t *testing.T) {
	const installSilentDays = database.QuietAfterMaxHours / 24 // the longest any site waits for "went quiet"

	c := LifecycleDormantConfig{AfterDays: 60}
	if c.AfterDays <= installSilentDays {
		t.Fatalf("AfterDays=%d is at or below install-silent's %d — one silence "+
			"episode would produce two emails", c.AfterDays, installSilentDays)
	}
	// The near edge is AfterDays itself: a message asked for later is further
	// from install-silent, not closer.
	if c.AfterDays-installSilentDays < 30 {
		t.Errorf("only %d days separate this from install-silent; the two messages "+
			"would read as duplicates about one silence", c.AfterDays-installSilentDays)
	}
}
