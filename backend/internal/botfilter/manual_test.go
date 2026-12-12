package botfilter

import "testing"

func TestTheManualVerdictIsNeverARule(t *testing.T) {
	if got := ManualVerdictID(); got != pinnedManualID {
		t.Fatalf("ManualVerdictID changed: %s, pinned %s", got, pinnedManualID)
	}
	if Rule(manualName).Valid() {
		t.Fatal("manual must never be a rule: the end-of-visit loop would compute it and release every manual hold")
	}
	if got := RuleForVerdictID(ManualVerdictID()); got != None {
		t.Fatalf("the manual verdict reads back as rule %q", got)
	}
	if !IsVerdictID(ManualVerdictID()) {
		t.Error("the manual verdict is this package's")
	}
	for _, r := range Rules {
		if !IsVerdictID(r.VerdictID()) {
			t.Errorf("%s's verdict is this package's", r)
		}
		if r.VerdictID() == ManualVerdictID() {
			t.Errorf("%s shares the manual verdict id", r)
		}
	}
	for _, id := range []string{"", "00000000-0000-0000-0000-000000000000", "6b1d0e2a-9c44-4f1b-8e5a-3d7721c09f10", "not-a-uuid"} {
		if IsVerdictID(id) {
			t.Errorf("%q is not one of this package's verdict ids", id)
		}
	}
}
