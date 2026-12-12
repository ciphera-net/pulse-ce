package database

import "testing"

// TestConnectOutcomeFollowsTheSource pins the decision ConnectGSCConnection and ConnectBunnyConnection take before
// they write anything: rows are kept only when a connection exists AND names the same property or pull zone. Any
// other answer deletes rows (ConnectNew, ConnectSwitched), so a mix-up here is either lost data or two sources mixed
// on one chart. The SQL each outcome runs is pinned by connect_again_test.go against a real database.
func TestConnectOutcomeFollowsTheSource(t *testing.T) {
	for _, tc := range []struct {
		name               string
		exists, sameSource bool
		want               ConnectOutcome
	}{
		{"no connection", false, false, ConnectNew},
		// * With no row the comparison is against the zero value (an empty property, pull zone 0): it is not read.
		{"no connection, zero value compares equal", false, true, ConnectNew},
		{"the same property or pull zone", true, true, ConnectAgain},
		{"another property or pull zone", true, false, ConnectSwitched},
	} {
		if got := connectOutcome(tc.exists, tc.sameSource); got != tc.want {
			t.Errorf("%s: connectOutcome(%v, %v) = %q, want %q", tc.name, tc.exists, tc.sameSource, got, tc.want)
		}
	}
}

// The outcome is written into audit rows and returned to the client: its words are a contract.
func TestConnectOutcomeWords(t *testing.T) {
	for outcome, want := range map[ConnectOutcome]string{ConnectNew: "new", ConnectAgain: "again", ConnectSwitched: "switched"} {
		if string(outcome) != want {
			t.Errorf("outcome %q, want %q", outcome, want)
		}
	}
}
