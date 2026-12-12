package chevents

import (
	"strings"
	"testing"
)

// EngagementInput is opt-in: every reader that does not ask renders exactly as before (no
// human_signals anywhere), and the one that asks gets the engagement reports' folded bits as one more
// column, read from the engagement side only.
func TestEngagementInputIsOptIn(t *testing.T) {
	sc := Scope{Sites: "site_id = {site_id:UUID}", Time: HalfOpen("{from:DateTime64(6)}", "{to:DateTime64(6)}")}
	plain := Source(Join, "ev", sc)
	if strings.Contains(plain, "human_signals") {
		t.Fatalf("a reader that did not ask reads human_signals:\n%s", plain)
	}
	sc.EngagementInput = true
	with := Source(Join, "ev", sc)
	for _, want := range []string{
		engAlias + ".human_signals AS " + EngagementInputColumn,
		"SELECT site_id, event_ts, event_id, " + strings.Join(Measures, ", ") + ", human_signals FROM " + EngagementTable + " FINAL",
	} {
		if !strings.Contains(with, want) {
			t.Fatalf("EngagementInput lacks %q:\n%s", want, with)
		}
	}
	if strings.Replace(with, ", "+engAlias+".human_signals AS "+EngagementInputColumn, "", 1) == plain {
		t.Fatal("the engagement side does not select human_signals")
	}
	if Source(Columns, "ev", sc) != Source(Columns, "ev", Scope{}) {
		t.Fatal("Columns mode must ignore the scope")
	}
}
