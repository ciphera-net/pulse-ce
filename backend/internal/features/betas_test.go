package features

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"
)

// The list of Pulse's betas (betas.go). betas.json is read by the dashboard through /me, by Warden, and by the docs
// repo's Monday job straight from main, so its shape is a contract these tests hold. None of them depends on which
// betas the list holds today, or on there being any: a beta leaves the list in the change that stops reading its flag,
// and a week may have none. The one test about today's file is the release guard.

// withBetas stands list in for the parsed file until the test ends. Tests in this package do not run in parallel.
func withBetas(t *testing.T, list []Beta) {
	t.Helper()
	old := betas
	betas = list
	t.Cleanup(func() { betas = old })
}

// TestBetas_TheFileIsTheContract: betas.json is embedded, is not empty bytes, parses, and Betas() is exactly what it
// says in its order; every entry has exactly the keys "flag" and "name", spelled so (encoding/json would match "Flag"
// or "NAME" too, so the raw keys are read here, as the docs job reads them). The list itself may be empty.
//
// MUST FAIL ON: the file no longer embedded; an entry with a third key or a key in another case; Betas() reordering or
// dropping an entry.
func TestBetas_TheFileIsTheContract(t *testing.T) {
	if len(strings.TrimSpace(string(betasFile))) == 0 {
		t.Fatal("betas.json did not embed, or is empty bytes")
	}
	parsed, err := parseBetas(betasFile)
	if err != nil {
		t.Fatalf("betas.json breaks the contract: %v", err)
	}
	if !reflect.DeepEqual(parsed, Betas()) {
		t.Fatalf("Betas() = %+v; want the file's list %+v in its order", Betas(), parsed)
	}
	var raw []map[string]any
	if err := json.Unmarshal(betasFile, &raw); err != nil {
		t.Fatalf("betas.json: %v", err)
	}
	for i, entry := range raw {
		if len(entry) != 2 || entry["flag"] == nil || entry["name"] == nil {
			t.Errorf("entry %d has keys %v; want exactly flag and name", i, entry)
		}
	}
}

// TestBetas_EveryEntryIsABeta: no empty or padded flag or name, no flag twice, and no kill switch (a kill switch stops
// something; offering it on a Beta tab would let a team switch a stop on).
//
// MUST FAIL ON: a duplicate flag; an empty name; a kill switch's flag in the list.
func TestBetas_EveryEntryIsABeta(t *testing.T) {
	seen := map[string]bool{}
	for _, b := range Betas() {
		if b.Flag == "" || b.Name == "" || strings.TrimSpace(b.Flag) != b.Flag || strings.TrimSpace(b.Name) != b.Name {
			t.Errorf("%+v: an empty or padded flag or name", b)
		}
		if seen[b.Flag] {
			t.Errorf("%s is listed twice", b.Flag)
		}
		seen[b.Flag] = true
		if IsKillSwitch(b.Flag) {
			t.Errorf("%s is a kill switch, never a beta", b.Flag)
		}
	}
}

// TestBetas_ReleasedFeaturesAreNotListed is the release guard on today's file: a beta leaves the list in the change that
// stops reading its flag, so the features already released to everyone are not in it (the dashboard's tests guarded
// the same four).
func TestBetas_ReleasedFeaturesAreNotListed(t *testing.T) {
	for _, released := range []string{"event-filters", "dashboard-widgets", "new-visitors", "whats-new"} {
		for _, b := range Betas() {
			if b.Flag == released {
				t.Errorf("%s was released to everyone and is still listed as a beta", released)
			}
		}
	}
}

// Betas hands out a copy: a caller that changes it cannot change what /me or the next caller reads.
func TestBetas_ReturnsACopy(t *testing.T) {
	withBetas(t, []Beta{{Flag: "one", Name: "One"}, {Flag: "two", Name: "Two"}})
	got := Betas()
	got[0] = Beta{Flag: "changed", Name: "Changed"}
	if Betas()[0] != (Beta{Flag: "one", Name: "One"}) {
		t.Errorf("changing the returned list changed the list: %+v", Betas()[0])
	}
}

// TestParseBetas_RefusesWhatBreaksTheContract: every way a hand edit of betas.json can break the contract is refused,
// with an error, at start-up and in the test above, before the docs job or the dashboard reads it.
//
// MUST FAIL ON: any one of these accepted: a missing check lets a list through that the docs job or the dashboard would
// misread (an object instead of a list, a null, trailing text, a key in another case, a third key, a number or null
// where a string belongs, an empty or padded value, a flag twice, a kill switch).
func TestParseBetas_RefusesWhatBreaksTheContract(t *testing.T) {
	for _, c := range []struct{ name, body string }{
		{"an object, not a list", `{"flag": "a", "name": "A"}`},
		{"null", `null`},
		{"empty bytes", ``},
		{"not JSON", `[{"flag": "a", "name": "A"},]`},
		{"text after the list", `[{"flag": "a", "name": "A"}] []`},
		{"an entry that is not an object", `["a"]`},
		{"a null entry", `[null]`},
		{"no name", `[{"flag": "a"}]`},
		{"no flag", `[{"name": "A"}]`},
		{"a key in another case", `[{"Flag": "a", "name": "A"}]`},
		{"a third key", `[{"flag": "a", "name": "A", "since": "2026-11-30"}]`},
		{"a number for a flag", `[{"flag": 7, "name": "A"}]`},
		{"a null name", `[{"flag": "a", "name": null}]`},
		{"an empty flag", `[{"flag": "", "name": "A"}]`},
		{"an empty name", `[{"flag": "a", "name": ""}]`},
		{"a padded flag", `[{"flag": " a", "name": "A"}]`},
		{"a padded name", `[{"flag": "a", "name": "A "}]`},
		{"a flag twice", `[{"flag": "a", "name": "A"}, {"flag": "a", "name": "B"}]`},
		{"a kill switch", `[{"flag": "` + CustomerEmailDisabled + `", "name": "Emails"}]`},
	} {
		if got, err := parseBetas([]byte(c.body)); err == nil {
			t.Errorf("%s: accepted as %+v; want an error", c.name, got)
		}
	}
}

// TestBetas_AnEmptyListIsAcceptedEndToEnd: a week with no beta is a list like any other. An empty file list parses to
// an empty list, not nil, Betas() hands it out, and the operator's view sends `"betas":[]` with a count of 0 (the
// /me half is TestMeBetas_AnEmptyListIsAnArray in internal/api).
//
// MUST FAIL ON: an empty list refused at start-up; a nil list, which encodes as null and reads as an error page.
func TestBetas_AnEmptyListIsAcceptedEndToEnd(t *testing.T) {
	list, err := parseBetas([]byte(" [ ] \n"))
	if err != nil || list == nil || len(list) != 0 {
		t.Fatalf("parseBetas([]) = %#v, %v; want an empty list", list, err)
	}
	withBetas(t, list)
	if got := Betas(); got == nil || len(got) != 0 {
		t.Fatalf("Betas() = %#v; want an empty list", got)
	}
	v := ReadSwitches(OffView(), Betas(), &Teams{List: []Team{{ID: "org-1"}}}, time.Date(2026, 11, 30, 21, 0, 0, 0, time.UTC))
	body, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), `"betas":[]`) || v.Counts.Betas != 0 || len(v.Switches) == 0 {
		t.Errorf("the view of an empty list = %s; want \"betas\":[] with a count of 0, and the switches", body)
	}
}
