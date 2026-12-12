package api

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

// unknownDomainLines decodes the JSON log lines written so far.
func unknownDomainLines(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()
	var lines []map[string]any
	for _, raw := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if raw == "" {
			continue
		}
		var line map[string]any
		if err := json.Unmarshal([]byte(raw), &line); err != nil {
			t.Fatalf("log line is not JSON: %q: %v", raw, err)
		}
		lines = append(lines, line)
	}
	return lines
}

// * The refused-domain log is the visible half of the 404 (the counter is the rate). It names no address, neither the
// * claimed domain nor the page's host (R90), and it stays bounded whatever is posted: one line at a window's first
// * refusal, and when the next window opens one line counting the full window's events and distinct domains, the
// * count marked a floor once more domains arrived than it holds.
// *
// * MUTATION CHECK: log the domain on either line and the address checks go red; log at every refusal (drop `first`)
// * and the first window writes five lines; never reset the window and the summary never comes; count a repeated
// * domain twice and distinct_domains goes red.
func TestUnknownDomainLogCountsAndNamesNoAddress(t *testing.T) {
	var buf bytes.Buffer
	now := time.Date(2026, 11, 6, 9, 0, 0, 0, time.UTC)
	l := newUnknownDomainLogger(10*time.Minute, 2)
	l.now = func() time.Time { return now }
	l.logger = func() *slog.Logger { return slog.New(slog.NewJSONHandler(&buf, nil)) }
	addresses := []string{"a.example", "b.example", "c.example", "d.example", "e.example"}
	noAddress := func(window string) {
		t.Helper()
		for _, a := range addresses {
			if strings.Contains(buf.String(), a) {
				t.Errorf("%s: a line names %s: %s", window, a, buf.String())
			}
		}
		for _, line := range unknownDomainLines(t, &buf) {
			for _, key := range []string{"domain", "page_host", "host"} {
				if _, named := line[key]; named {
					t.Errorf("%s: a line carries %q: %v", window, key, line)
				}
			}
		}
	}

	l.note("a.example")
	l.note("a.example") // the same domain again: one distinct domain, two events
	l.note("b.example")
	l.note("c.example") // over the cap of two: the distinct count becomes a floor
	l.note("d.example")

	lines := unknownDomainLines(t, &buf)
	if len(lines) != 1 || !strings.Contains(lines[0]["msg"].(string), "no site is registered under its domain") {
		t.Fatalf("the first window wrote %d lines, want one, at its first refusal: %s", len(lines), buf.String())
	}
	noAddress("first window")

	// * The next window: the full window counted in one line, then this window's first refusal.
	buf.Reset()
	now = now.Add(10 * time.Minute)
	l.note("a.example")
	lines = unknownDomainLines(t, &buf)
	if len(lines) != 2 {
		t.Fatalf("the next window wrote %d lines, want 2 (the last window counted, then its own first): %s", len(lines), buf.String())
	}
	if lines[0]["refused_events"] != float64(5) || lines[0]["distinct_domains"] != float64(2) || lines[0]["distinct_domains_at_least"] != true {
		t.Errorf("the last window's count = %v; want 5 events, 2 distinct domains counted, marked a floor", lines[0])
	}
	if !strings.Contains(lines[1]["msg"].(string), "no site is registered under its domain") {
		t.Errorf("the second line = %v, want the window's first refusal", lines[1])
	}
	noAddress("second window")

	// * A window whose domains all fit is counted exactly.
	buf.Reset()
	now = now.Add(10 * time.Minute)
	l.note("e.example")
	lines = unknownDomainLines(t, &buf)
	if len(lines) != 2 || lines[0]["refused_events"] != float64(1) || lines[0]["distinct_domains"] != float64(1) || lines[0]["distinct_domains_at_least"] != false {
		t.Fatalf("after a window of one refusal: %v, want it counted exactly, then the new window's first", lines)
	}
	noAddress("third window")
}

// The log lines that named a site's address until 10-12-2026 (R90) stay without one: ingest's lookup failure and
// refusal, the install check, the picture sweep and the monitoring default's homepage check name the site by its id.
// Read from the source: no key of these files names an address. Each line's own test proves what it says instead.
//
// MUTATION CHECK: put "domain", domain back on events.go's lookup failure (no behaviour test reaches it: it needs the
// database to fail) and this fails.
func TestTheLinesThatNamedAnAddressNameNone(t *testing.T) {
	key := regexp.MustCompile(`"(domain|page_host|host|url)",`)
	for _, f := range []string{"events.go", "unknown_domain_log.go", "install_check.go",
		"../performance/capture.go", "../jobs/monitoring_default_job.go"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(b), "slog.") {
			t.Fatalf("%s holds no log call: the guard is reading the wrong file", f)
		}
		for i, line := range strings.Split(string(b), "\n") {
			if key.MatchString(line) {
				t.Errorf("%s:%d carries an address-named key: %s", f, i+1, strings.TrimSpace(line))
			}
		}
	}
}
