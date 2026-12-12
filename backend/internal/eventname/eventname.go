// Package eventname is the ONE definition of what a Pulse custom event may be called, shared by
// native ingest (internal/api) and the analytics import (internal/dataimport/upload, PULSE-120 M12),
// so an imported event can never be stored under a name native ingest would refuse.
package eventname

import (
	"regexp"
	"strconv"
	"strings"
)

// MaxLen is the longest event name Pulse stores, in bytes (the charset is ASCII).
const MaxLen = 64

// Pattern allows only letters, digits and underscores (privacy-safe: no free text, no PII).
var Pattern = regexp.MustCompile(`^[a-zA-Z0-9_]+$`)

// Valid validates an event name as native ingest does: at most MaxLen characters of Pattern.
// Returns an error message for a 400, or "" when valid. An EMPTY name is valid here — native ingest
// reads it as the default "pageview" — so a caller that needs a real name checks that itself
// (ImportTarget does).
func Valid(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if len(s) > MaxLen {
		return "name must be at most " + strconv.Itoa(MaxLen) + " characters"
	}
	if !Pattern.MatchString(s) {
		return "name must contain only letters, numbers, and underscores"
	}
	return ""
}

// Retired are event names Pulse used to collect and deliberately no longer does. Native ingest drops
// them before they are stored (internal/api/events.go says why), and an import may not revive them.
var Retired = map[string]struct{}{
	"rage_click":     {},
	"dead_click":     {},
	"content_copy":   {},
	"content_print":  {},
	"video_play":     {},
	"video_pause":    {},
	"video_complete": {},
}

// autocapturePrefix is the namespace of the tracker's interaction autocapture (pulse_click,
// pulse_copy, pulse_form_submit, …): names Pulse's own script owns.
const autocapturePrefix = "pulse_"

// ImportTarget reports why name cannot be the Pulse name an imported event is stored under, or ""
// when it can (design §3.12m12b.2): it must be a real, valid event name (Valid, and not empty), and
// none of "pageview", the tracker's pulse_* autocapture names or the Retired set. The three built-in
// names outbound_link, file_download and 404 ARE allowed: an import may add to them (M12-e).
func ImportTarget(name string) string {
	switch {
	case name == "" || strings.TrimSpace(name) != name:
		return "a Pulse name is required, with no surrounding spaces"
	case Valid(name) != "":
		return Valid(name)
	case name == "pageview":
		return "pageview is not an event name an import may use"
	case strings.HasPrefix(name, autocapturePrefix):
		return "pulse_ names belong to Pulse's own autocapture"
	}
	if _, retired := Retired[name]; retired {
		return name + " is a retired event name"
	}
	return ""
}
