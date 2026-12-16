// Package funnelspec is the ONE definition of what the steps of a funnel may be: how many, in which order,
// and what a step's name, value, category, type and property filters may say, with the exact message a
// refusal is answered with.
//
// It is a leaf (it imports only internal/database for the step type) so that everything that has to
// accept or refuse a funnel the way POST /funnels does can ask the same question: the funnel handlers in
// internal/api, and the demo site's provisioning, which creates funnels without going through HTTP.
//
// The rules are MOVED from internal/api's funnels.go, not rewritten, and internal/api's responses are
// byte for byte what they were. One thing stays outside on purpose: whether a funnel has MinSteps steps
// (create and update ask, the preview does not).
//
// A regex step is checked here, with Go's regexp: RE2 syntax, the engine family of ClickHouse's
// match(), which runs every funnel read. It used to be checked against Postgres's `~` operator, whose
// ARE engine accepts patterns match() refuses (a back-reference, a look-ahead), so such a funnel was
// stored and every read of it failed, and refuses some match() runs.
package funnelspec

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/ciphera/pulse-backend/internal/database"
)

const (
	// MinSteps: a one-step "funnel" is a pageview counter with a 100% conversion rate, creatable for
	// months by accident and never meaningful. Create and update refuse fewer; Validate does not (the
	// preview, which runs while the user is still composing, accepts a single step).
	MinSteps = 2

	// MaxStepNameLen bounds a step's display name, in bytes.
	MaxStepNameLen = 100

	// MaxPageStepValueLen bounds a page step's value, in bytes. It is internal/api's MaxPathLen, and a
	// test in that package fails if the two ever differ.
	MaxPageStepValueLen = 2048

	// MaxEventStepValueLen bounds an event step's event name. Goals cap their event_name at 64 with a
	// strict charset, but funnels must be able to reference whatever the ingest pipeline actually
	// stored, so only the length is bounded here, generously.
	MaxEventStepValueLen = 200

	// MaxPropertyFilters bounds the property filters on one step.
	MaxPropertyFilters = 10
	// MaxPropertyFilterKey and MaxPropertyFilterVal bound a property filter's key and value, in bytes.
	MaxPropertyFilterKey = 200
	MaxPropertyFilterVal = 2000
)

var (
	allowedStepTypes      = map[string]bool{"exact": true, "contains": true, "regex": true}
	allowedStepCategories = map[string]bool{"page": true, "event": true}
	allowedPropertyOps    = map[string]bool{"is": true, "is_not": true, "contains": true, "not_contains": true}
)

// tooLong is internal/api's MaxLength: the message for a string over max bytes, "" when it fits. It is
// spelled out here because this package cannot import internal/api; a test there fails if the wording
// ever differs.
func tooLong(s string, max int, fieldName string) string {
	if len(s) > max {
		return fieldName + " must be at most " + strconv.Itoa(max) + " characters"
	}
	return ""
}

// Normalize puts the steps in the form Validate and the store expect, in place. Create, update and the
// preview call it before Validate.
//
//   - Each step's Order is its place in the list, 0, 1, 2, ... The order of a funnel's steps is their
//     position, so a client does not have to repeat it: the dashboard's editor sends none, and until
//     16-12-2026 only the preview numbered the steps, so every save from that editor was refused "steps
//     must have sequential order" while its preview of the same steps passed.
//   - The spaces around every step's value and every property filter's key and value are trimmed. The
//     editor checks the trimmed text but sends what was typed, so a pasted "/pricing " was stored as it
//     came and an exact step never matched; an all-space value is then refused as empty. A step's name is
//     a label and is left as typed.
func Normalize(steps []database.FunnelStep) {
	for i := range steps {
		steps[i].Order = i
		steps[i].Value = strings.TrimSpace(steps[i].Value)
		for j := range steps[i].PropertyFilters {
			pf := &steps[i].PropertyFilters[j]
			pf.Key = strings.TrimSpace(pf.Key)
			pf.Value = strings.TrimSpace(pf.Value)
		}
	}
}

// Validate validates step order (sequential 0,1,...), name/value, category, type, a regex step's
// pattern, and property filters. It returns an error message for BadRequest or "" if valid.
//
// It does NOT enforce MinSteps: the preview endpoint deliberately accepts a single step while a funnel is
// still being composed, so create and update check the count themselves. It does not trim either: the
// handlers call Normalize first.
func Validate(steps []database.FunnelStep) string {
	// * Validate the count HERE so the caller gets a 400 — without this the
	// * database.MaxFunnelSteps cap fires deep in CreateFunnel and surfaces
	// * as a 500 "Failed to create funnel".
	if len(steps) > database.MaxFunnelSteps {
		return "a funnel has at most " + strconv.Itoa(database.MaxFunnelSteps) + " steps"
	}

	// * Duplicate steps are LEGAL since 31-08-2026 (decision, reversing
	// * the August OPEN-1 deferral): the engine matches per-step booleans, not
	// * a first-match-wins CASE, so a revisit funnel (/ → /pricing → /)
	// * completes its later duplicate step on a strictly-later matching event.
	// * The rejection that used to live here protected against a zero the
	// * engine no longer produces.

	for i, step := range steps {
		if step.Order != i {
			return "steps must have sequential order (0, 1, 2, ...)"
		}
		if msg := tooLong(step.Name, MaxStepNameLen, "steps["+strconv.Itoa(i)+"].name"); msg != "" {
			return msg
		}
		if step.Value == "" {
			return "steps[" + strconv.Itoa(i) + "].value is required"
		}

		category := step.GetCategory()
		if !allowedStepCategories[category] {
			return "steps[" + strconv.Itoa(i) + "].category must be 'page' or 'event'"
		}

		if category == "page" {
			if !allowedStepTypes[step.Type] {
				return "steps[].type must be one of: exact, contains, regex"
			}
			if msg := tooLong(step.Value, MaxPageStepValueLen, "steps["+strconv.Itoa(i)+"].value"); msg != "" {
				return msg
			}
			// * An exact page step matches the stored path verbatim, and stored
			// * paths always start with '/' — an exact value without it can
			// * never match anything and reads as a silent zero forever.
			if step.Type == "exact" && !strings.HasPrefix(step.Value, "/") {
				return "steps[" + strconv.Itoa(i) + "].value should be a path starting with / (e.g. /pricing)"
			}
			// * The pattern is checked by the engine family that runs it: ClickHouse's
			// * match() is RE2, and Go's regexp takes RE2 syntax (see the package doc).
			if step.Type == "regex" {
				if _, err := regexp.Compile(step.Value); err != nil {
					return "steps[" + strconv.Itoa(i) + "].value is not a valid regular expression"
				}
			}
			// * A page step matches a path. Property filters belong to event steps:
			// * the engine never reads them on a page step, so one sent here was stored
			// * and ignored.
			if len(step.PropertyFilters) > 0 {
				return "steps[" + strconv.Itoa(i) + "]: property filters only apply to event steps"
			}
		} else {
			// Event steps only support exact matching
			if step.Type != "" && step.Type != "exact" {
				return "steps[" + strconv.Itoa(i) + "]: event steps only support exact matching"
			}
			if msg := tooLong(step.Value, MaxEventStepValueLen, "steps["+strconv.Itoa(i)+"].value"); msg != "" {
				return msg
			}
		}

		// Validate property filters
		if len(step.PropertyFilters) > MaxPropertyFilters {
			return fmt.Sprintf("steps[%d]: maximum %d property filters allowed", i, MaxPropertyFilters)
		}
		for j, pf := range step.PropertyFilters {
			if pf.Key == "" {
				return fmt.Sprintf("steps[%d].property_filters[%d]: key is required", i, j)
			}
			if len(pf.Key) > MaxPropertyFilterKey {
				return fmt.Sprintf("steps[%d].property_filters[%d]: key exceeds %d characters", i, j, MaxPropertyFilterKey)
			}
			if len(pf.Value) > MaxPropertyFilterVal {
				return fmt.Sprintf("steps[%d].property_filters[%d]: value exceeds %d characters", i, j, MaxPropertyFilterVal)
			}
			if !allowedPropertyOps[pf.Operator] {
				return fmt.Sprintf("steps[%d].property_filters[%d]: operator must be one of: is, is_not, contains, not_contains", i, j)
			}
		}
	}
	return ""
}
