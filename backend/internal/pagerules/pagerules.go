package pagerules

import (
	"regexp"
	"strings"
	"time"
	"unicode"
)

// Action represents the result of evaluating a path against page rules.
type Action int

const (
	ActionNone Action = iota
	ActionExclude
	ActionGroup
	// ActionKeep pins a path as static: it is stored verbatim, skipping both shape
	// auto-grouping and learned-parent grouping. Design §3.2 — the "pin a parent as
	// static" control, reusing the manual-rules list customers already know.
	ActionKeep
)

// Rule defines a page rule with a type, glob pattern, and optional label.
type Rule struct {
	Type    string `json:"type"`            // "exclude", "group" or "keep"
	Pattern string `json:"pattern"`         // glob pattern
	Label   string `json:"label,omitempty"` // grouping label (for "group" type only; "keep" needs none)
}

// LearnedDynamicParent is one entry in sites.learned_dynamic_parents (migration 202): a parent
// path the path-cardinality job (internal/pathcardinality) has learned holds mostly opaque ids as
// children. Template is the parent in GROUPED form ("/sites/:id/visitors"), so learning composes
// with the shape rules — see GroupLearnedParent.
//
// Learning never un-learns (design §3.1): once a template is in a site's list it stays forever, so
// a parent that once held ids keeps grouping even if its traffic shape later changes. Children and
// Share are the evidence recorded AT the moment it was learned, not a live figure — they are never
// updated after the fact.
type LearnedDynamicParent struct {
	Template  string    `json:"template"`
	LearnedAt time.Time `json:"learned_at"`
	Children  int       `json:"children"`
	Share     float64   `json:"share"`
	// ReprocessedAt is nil until reprocess.Trigger has actually rewritten this site's events and
	// rebuilt page_daily under a grouping that includes THIS entry. It is written by
	// internal/pathcardinality.learnSite, never by the persist step that first adds the entry —
	// being in the list and having been reprocessed are different facts, and collapsing them is
	// the bug this field exists to prevent: a Trigger call can fail (or be skipped because
	// another reprocess for the site is already in flight) after the entry is already
	// persisted, and without a durable "still pending" marker the job would move on and never
	// retry it, leaving Pages/page_daily permanently ungrouped for that parent. A nil value here
	// is what the next hourly pass uses to know which entries still need a Trigger call, even
	// when it learned nothing new that pass.
	ReprocessedAt *time.Time `json:"reprocessed_at,omitempty"`
}

// MatchPattern performs glob matching where * matches exactly one path segment
// and ** matches one or more segments.
func MatchPattern(pattern, path string) bool {
	patParts := splitPath(pattern)
	pathParts := splitPath(path)
	return matchParts(patParts, pathParts)
}

// Segments splits a URL path into its segments, handling the root path specially ("/" has zero
// segments). Exported for internal/pathcardinality, which needs the same split MatchPattern and
// AutoGroup use internally to derive a path's parent and last segment.
func Segments(p string) []string {
	return splitPath(p)
}

// splitPath splits a URL path into segments, handling the root path specially.
func splitPath(p string) []string {
	p = strings.TrimRight(p, "/")
	if p == "" {
		return []string{}
	}
	return strings.Split(p[1:], "/") // skip leading /
}

// matchParts recursively matches pattern parts against path parts.
func matchParts(pattern, path []string) bool {
	for len(pattern) > 0 {
		seg := pattern[0]
		pattern = pattern[1:]

		if seg == "**" {
			// ** must match one or more segments
			if len(path) == 0 {
				return false
			}
			// If ** is the last pattern segment, it matches everything remaining
			if len(pattern) == 0 {
				return len(path) > 0
			}
			// Try matching the rest of the pattern at each position
			for i := 1; i <= len(path); i++ {
				if matchParts(pattern, path[i:]) {
					return true
				}
			}
			return false
		}

		if len(path) == 0 {
			return false
		}

		if seg != "*" && seg != path[0] {
			return false
		}

		// * matches exactly one segment, literal matches exact text
		path = path[1:]
	}

	return len(path) == 0
}

// Evaluate checks a path against an ordered list of rules. First match wins.
// Returns the action and label for the matching rule.
func Evaluate(rules []Rule, path string) (Action, string) {
	for _, r := range rules {
		if MatchPattern(r.Pattern, path) {
			switch r.Type {
			case "exclude":
				return ActionExclude, r.Label
			case "group":
				return ActionGroup, r.Label
			case "keep":
				return ActionKeep, r.Label
			}
		}
	}
	return ActionNone, ""
}

var (
	uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	hexPattern  = regexp.MustCompile(`^[0-9a-fA-F]+$`)
)

// isDynamic detects whether a path segment looks like a dynamic identifier.
// Only matches patterns with zero false-positive risk on slugs/page names:
//   - UUIDs (8-4-4-4-12 hex)
//   - Pure numeric IDs (4+ digits)
//   - Pure hex strings (16+ chars) — catches hashes, MongoDB ObjectIDs, hex tokens
//
// Intentionally does NOT detect: nanoids, base64 tokens, mixed alphanumeric tokens.
// These overlap with slugs and page names. Use manual group rules for those.
func isDynamic(seg string) bool {
	if seg == "" {
		return false
	}

	// UUID pattern (8-4-4-4-12 hex)
	if uuidPattern.MatchString(seg) {
		return true
	}

	// Pure numeric 4+ digits (e.g. /posts/12345)
	if len(seg) >= 4 && isAllDigits(seg) {
		return true
	}

	// Pure hex string 16+ chars (e.g. hashes, MongoDB ObjectIDs, hex tokens)
	// Cannot false-positive on slugs — slugs always contain non-hex letters (g-z)
	if len(seg) >= 16 && hexPattern.MatchString(seg) {
		return true
	}

	return false
}

func isAllDigits(s string) bool {
	for _, r := range s {
		if !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

// AutoGroup detects dynamic segments in a path and replaces them with :id.
// Returns the grouped path and whether any grouping was applied.
func AutoGroup(path string) (string, bool) {
	if path == "/" {
		return "/", false
	}

	parts := splitPath(path)
	grouped := false

	for i, seg := range parts {
		if isDynamic(seg) {
			parts[i] = ":id"
			grouped = true
		}
	}

	return "/" + strings.Join(parts, "/"), grouped
}

// GroupLearnedParent replaces a path's last segment with :id when the path's PARENT (everything
// but the last segment) matches one of the site's learned templates exactly. path is expected to
// have already been through AutoGroup (design §3.1's order: manual rules → shape AutoGroup →
// learned parents), so a parent segment that shape rules already caught — "/sites/<uuid>/visitors"
// having become "/sites/:id/visitors" — is compared in its GROUPED form, matching how the
// path-cardinality job derives a template from raw traffic (see internal/pathcardinality).
//
// A path with fewer than two segments (no parent to speak of — "/pricing") never matches, and a
// last segment that is already ":id" is left alone rather than being "grouped" a second time.
func GroupLearnedParent(learned []LearnedDynamicParent, path string) (string, bool) {
	if len(learned) == 0 {
		return path, false
	}
	parts := splitPath(path)
	if len(parts) < 2 {
		return path, false
	}
	if parts[len(parts)-1] == ":id" {
		return path, false
	}

	parent := "/" + strings.Join(parts[:len(parts)-1], "/")
	for _, l := range learned {
		if l.Template == parent {
			parts[len(parts)-1] = ":id"
			return "/" + strings.Join(parts, "/"), true
		}
	}
	return path, false
}

// ApplyRules is the single per-event grouping decision, shared by ingestnorm.ApplyPageRules (live
// ingest and the analytics-import pipeline) and Reprocessor.Run below. It lives here — not in
// ingestnorm, which already imports this package — because Reprocessor lives in THIS package and
// cannot import ingestnorm without a cycle; keeping the decision itself here means the reprocessor
// and live ingest can never drift apart on ordering, which the previous, duplicated implementation
// risked the moment either copy changed.
//
// Order (design §3.1): manual rules (first match wins: exclude, keep, or group) → shape AutoGroup →
// learned parents. Both grouping stages are skipped once a manual rule has already decided the
// outcome ("keep" stores path verbatim; "group" stores its label), and both are gated on autoGroup
// — a site that has turned auto-grouping off gets neither shape grouping nor learned-parent
// grouping, since learning itself only ever runs for sites with auto-grouping on.
//
// Privacy (design §3.1): raw is nil whenever nothing changed the path, or whenever a MANUAL exclude
// matched. It carries the pre-grouping path when shape rules or a manual "group" rule matched. It
// is explicitly reset to nil when a learned-parent grouping is what changed the path, even if shape
// grouping also touched an earlier segment of the same path — a learned-parent child may be a
// capability, and raw_path lives for the full retention window.
func ApplyRules(rules []Rule, autoGroup bool, learned []LearnedDynamicParent, path string) (stored string, raw *string, excluded bool) {
	stored = path
	matched := false
	if len(rules) > 0 {
		action, label := Evaluate(rules, path)
		switch action {
		case ActionExclude:
			return path, nil, true
		case ActionKeep:
			return path, nil, false
		case ActionGroup:
			rp := path
			raw = &rp
			stored = label
			matched = true
		}
	}
	if !matched && autoGroup {
		if grouped, didGroup := AutoGroup(stored); didGroup {
			rp := stored
			raw = &rp
			stored = grouped
		}
		if grouped, didGroup := GroupLearnedParent(learned, stored); didGroup {
			stored = grouped
			raw = nil
		}
	}
	return stored, raw, false
}

// Reapply is the rule pipeline for an event that is ALREADY stored: what its path, raw_path and
// excluded columns become under the current rules. Both reprocessing paths call it — the Postgres
// rewrite of `events` (Reprocessor.Run) and the ClickHouse rewrite of `pulse.events`
// (internal/eventstore, after the ingest cut) — so the two can never disagree about a row.
//
// The source is the row's pre-grouping path (rawPath when set, else path), and the result is
// ApplyRules' over it, with one difference that only reprocessing has: a manual EXCLUDE keeps
// whatever raw_path the row already carries (an excluded event never reaches storage at live
// ingest, so ApplyRules has no row to preserve anything of).
func Reapply(rules []Rule, autoGroup bool, learned []LearnedDynamicParent, path string, rawPath *string) (stored string, raw *string, excluded bool) {
	source := path
	if rawPath != nil {
		source = *rawPath
	}
	if action, _ := Evaluate(rules, source); action == ActionExclude {
		return source, rawPath, true
	}
	return ApplyRules(rules, autoGroup, learned, source)
}
