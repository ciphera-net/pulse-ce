package chdash

import (
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
)

// TestDashboardStatementsFollowHoldsVisibility pins that every unfiltered build, the imported-history
// merge included, renders its statements when it runs. CERBERUS_HOLDS_VISIBILITY is applied by
// NewClient after package init, so a setup sequence kept in a package var keeps the held-session
// anti-join after the lever is set to off: imported builds would then hide sessions that every
// other build shows again, for as long as a rollback lasts.
func TestDashboardStatementsFollowHoldsVisibility(t *testing.T) {
	if !database.HoldsVisibility() {
		t.Fatal("the process default must hide held sessions")
	}
	t.Cleanup(func() { database.SetHoldsVisibility(true) })
	for _, imported := range []bool{false, true} {
		database.SetHoldsVisibility(true)
		on, _, _ := dashboardStatements(imported)
		database.SetHoldsVisibility(false)
		off, _, _ := dashboardStatements(imported)
		if !strings.Contains(strings.Join(on, ";\n"), "conviction_holds") {
			t.Errorf("imported=%v: the setup does not hide held sessions with the lever on", imported)
		}
		if strings.Contains(strings.Join(off, ";\n"), "conviction_holds") {
			t.Errorf("imported=%v: the setup still hides held sessions with the lever off", imported)
		}
	}
}
