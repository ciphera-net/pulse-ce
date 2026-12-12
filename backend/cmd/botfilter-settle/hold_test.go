package main

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestLoadSessionsRefusesAPastingMistake(t *testing.T) {
	got, err := loadSessions(strings.NewReader("# the clickless visits\n\ns-1\n  s-2  \n#s-3\n"))
	if err != nil || strings.Join(got, ",") != "s-1,s-2" {
		t.Fatalf("got %v %v", got, err)
	}
	var many strings.Builder
	for i := 0; i <= maxHoldSessions; i++ {
		fmt.Fprintf(&many, "s-%d\n", i)
	}
	for name, in := range map[string]string{
		"a duplicate":    "s-1\ns-1\n",
		"a space":        "s-1 s-2\n",
		"a tab":          "s-1\ts-2\n",
		"too long":       strings.Repeat("x", maxSessionIDLen+1) + "\n",
		"nothing":        "# only a comment\n\n",
		"too many":       many.String(),
		"an empty input": "",
	} {
		if got, err := loadSessions(strings.NewReader(in)); err == nil {
			t.Errorf("%s: accepted %d sessions", name, len(got))
		}
	}
}

func TestValidateHoldNamesWhatIsWrongBeforeAnythingOpens(t *testing.T) {
	const site, op = "6f1c2c1e-4b7e-4a51-9b40-0c2a9a6d7e11", "44444444-4444-4444-8444-444444444444"
	night := time.Date(2026, 11, 26, 2, 0, 0, 0, time.UTC)
	peak := time.Date(2026, 11, 26, 15, 0, 0, 0, time.UTC)
	if err := validateHold(site, op, "clickless visits, read by hand", 7, peak); err != nil {
		t.Fatalf("a week in the peak is allowed: %v", err)
	}
	if err := validateHold(site, op, "why", 30, night); err != nil {
		t.Fatalf("30 days at night is allowed: %v", err)
	}
	for name, c := range map[string]struct {
		site, op, note string
		window         int
		at             time.Time
	}{
		"no site":                 {"", op, "why", 7, night},
		"not a site id":           {"example.com", op, "why", 7, night},
		"no operator":             {site, "", "why", 7, night},
		"no note":                 {site, op, "   ", 7, night},
		"a note too long":         {site, op, strings.Repeat("x", maxNoteLen+1), 7, night},
		"no window":               {site, op, "why", 0, night},
		"too long a reach":        {site, op, "why", maxHoldWindow + 1, night},
		"a long read in the peak": {site, op, "why", 8, peak},
	} {
		if err := validateHold(c.site, c.op, c.note, c.window, c.at); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if !inPeak(time.Date(2026, 11, 26, 13, 0, 0, 0, time.UTC)) || inPeak(time.Date(2026, 11, 26, 20, 30, 0, 0, time.UTC)) {
		t.Error("the peak is 13:00 up to 20:30 UTC")
	}
}

// A refused run opens nothing: the arguments and the list are checked first, and the exit code is 2.
func TestRunHoldRefusesBeforeConnecting(t *testing.T) {
	str := func(s string) *string { return &s }
	on, window := true, 7
	o := holdOptions{hold: &on, site: str("6f1c2c1e-4b7e-4a51-9b40-0c2a9a6d7e11"), operator: str("44444444-4444-4444-8444-444444444444"),
		note: str("why"), list: str("-"), window: &window}
	var out, errs bytes.Buffer
	if code := runHold(o, true, strings.NewReader("s-1\ns-1\n"), &out, &errs, time.Date(2026, 11, 26, 2, 0, 0, 0, time.UTC)); code != 2 {
		t.Fatalf("a duplicate in the list: exit %d, want 2 (%s)", code, errs.String())
	}
	o.list = str("")
	if code := runHold(o, true, strings.NewReader("s-1\n"), &out, &errs, time.Date(2026, 11, 26, 2, 0, 0, 0, time.UTC)); code != 2 {
		t.Fatalf("no list: exit %d, want 2", code)
	}
}
