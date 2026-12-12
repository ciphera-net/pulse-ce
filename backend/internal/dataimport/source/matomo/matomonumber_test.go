package matomo

import (
	"encoding/json"
	"testing"
)

// A count is a JSON number or a JSON string of digits (Matomo writes both, for one field name); nothing
// else decodes, and nothing is ever coerced to 0.
func TestDataImportMatomoNumberDecodes(t *testing.T) {
	for in, want := range map[string]int64{`12`: 12, `"12"`: 12, `0`: 0, `"0"`: 0, ` 7 `: 7, `"1577"`: 1577,
		`9223372036854775807`: 9223372036854775807} {
		var n matomoNumber
		if err := json.Unmarshal([]byte(in), &n); err != nil || int64(n) != want {
			t.Errorf("%s decoded to %d, %v; want %d", in, n, err, want)
		}
	}
	for _, in := range []string{`""`, `"-1"`, `-1`, `1.5`, `"1.5"`, `1e3`, `"1e3"`, `true`, `"abc"`, `"12 "`, `[]`, `{}`,
		`"9223372036854775808"`, `null`} {
		var n matomoNumber = 42
		if err := json.Unmarshal([]byte(in), &n); err == nil {
			t.Errorf("%s decoded to %d; it must be an error", in, n)
		}
	}
}

// A field that may be absent is a pointer: absent is nil, zero is zero — the "absent, never zero" rule
// entry_nb_visits and exit_nb_visits follow on the real capture.
func TestDataImportMatomoAbsentIsNotZero(t *testing.T) {
	var r pageRow
	if err := json.Unmarshal([]byte(`{"label":"/","nb_visits":"3","nb_hits":3}`), &r); err != nil {
		t.Fatal(err)
	}
	if r.EntryNbVisits != nil || r.NbVisits != 3 {
		t.Fatalf("absent entry_nb_visits = %v, nb_visits = %d", r.EntryNbVisits, r.NbVisits)
	}
	if err := json.Unmarshal([]byte(`{"label":"/","nb_visits":3,"nb_hits":3,"entry_nb_visits":"0","entry_nb_uniq_visitors":0}`), &r); err != nil {
		t.Fatal(err)
	}
	if r.EntryNbVisits == nil || *r.EntryNbVisits != 0 || r.EntryNbUniqVisitors == nil {
		t.Fatalf("a present zero decoded to %v", r.EntryNbVisits)
	}
	// * One row, both typings, as the real Actions.get*PageUrls rows carry them.
	if err := json.Unmarshal([]byte(`{"label":"/blog/","entry_nb_uniq_visitors":2,"entry_nb_visits":"2","nb_visits":3,"nb_hits":3}`), &r); err != nil ||
		*r.EntryNbVisits != 2 || *r.EntryNbUniqVisitors != 2 {
		t.Fatalf("a mixed row: %v %+v", err, r)
	}
}

// A label is a string, or a bare number where PHP kept it as an integer key.
func TestDataImportMatomoStringDecodes(t *testing.T) {
	for in, want := range map[string]string{`"Chrome"`: "Chrome", `2024`: "2024", `"Fujisawa (Endō)"`: "Fujisawa (Endō)"} {
		var s matomoString
		if err := json.Unmarshal([]byte(in), &s); err != nil || string(s) != want {
			t.Errorf("%s = %q, %v", in, s, err)
		}
	}
	for _, in := range []string{`null`, `true`, `[]`, `{}`} {
		var s matomoString
		if err := json.Unmarshal([]byte(in), &s); err == nil {
			t.Errorf("%s decoded", in)
		}
	}
}
