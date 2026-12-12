package database

import (
	"slices"
	"strings"
	"testing"
)

// The dashboard's isAutomatic (pulse lib/dashboard/events.ts, AUTOMATIC_EVENTS) names these, plus every pulse_ name.
// A change to either list is a change to both: the Visitors page's Events column and the dashboard's "Your events" tab
// must count the same events.
func TestAutomaticEventNamesAreTheDashboards(t *testing.T) {
	want := []string{"outbound_link", "file_download", "404"}
	if !slices.Equal(AutomaticEventNames, want) {
		t.Fatalf("AutomaticEventNames = %v, want the dashboard's %v (with every %q name)", AutomaticEventNames, want, AutomaticEventPrefix)
	}
	if AutomaticEventPrefix != "pulse_" {
		t.Fatalf("AutomaticEventPrefix = %q, want pulse_", AutomaticEventPrefix)
	}
}

func TestIsSiteOwnEvent(t *testing.T) {
	for name, own := range map[string]bool{
		"pageview": false, "outbound_link": false, "file_download": false, "404": false,
		"pulse_click": false, "pulse_copy": false, "pulse_form_submit": false, "pulse_something_new": false,
		"purchase": true, "add_to_cart": true, "signup": true, "outbound": true, "pulse": true, "Purchase": true,
	} {
		if got := IsSiteOwnEvent(name); got != own {
			t.Errorf("IsSiteOwnEvent(%q) = %v, want %v", name, got, own)
		}
	}
}

func TestOwnEventCHNamesEveryAutomaticEvent(t *testing.T) {
	p := OwnEventCH()
	for _, n := range append([]string{"pageview"}, AutomaticEventNames...) {
		if !strings.Contains(p, "'"+n+"'") {
			t.Errorf("OwnEventCH() = %s, does not name %q", p, n)
		}
	}
	if !strings.Contains(p, "startsWith(event_name, 'pulse_')") {
		t.Errorf("OwnEventCH() = %s, does not exclude the pulse_ prefix", p)
	}
}
