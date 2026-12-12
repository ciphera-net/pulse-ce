package api

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// * PULSE-69's rule (ruled option A, `an internal note`
// * §2): the server cannot know whether the reader sees a team on their own
// * or as part of one, so a customer-visible sentence says no container word
// * at all — "team" only appears on a surface that exists only in team state
// * (Roles, the team chooser on /connect). That is a rule about wording, not
// * about code, so nothing enforces it by itself. This test does: it parses
// * every non-test .go file in this package and in internal/permissions and
// * fails on any string literal that reads as a sentence a customer could see
// * and still names an organization or a workspace, unless it is in the
// * allowlist below with a reason.

// organizationOrWorkspaceWord matches "organization"/"organisation"/"workspace",
// singular or plural, as a whole word, case-insensitively.
var organizationOrWorkspaceWord = regexp.MustCompile(`(?i)\b(organi[sz]ation|workspace)s?\b`)

// readsAsCustomerSentence is this test's definition of "prose, not a key": a
// string with at least one space and at least one letter. An identifier
// ("organizationID"), a JSON field name, a resource_type/action value
// ("organization", "org_deleted") and a route path ("/settings/organization/billing")
// never have both; a sentence always does.
func readsAsCustomerSentence(s string) bool {
	hasSpace, hasLetter := false, false
	for _, r := range s {
		switch {
		case r == ' ':
			hasSpace = true
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z'):
			hasLetter = true
		}
	}
	return hasSpace && hasLetter
}

// orgWordingAllowlist is every string literal, in the scanned packages, that
// still names an organization or a workspace and reads as a sentence, and why
// each one is not a customer-visible sentence in the sense this test cares
// about. Adding an entry should be rare: if this test fails on a NEW string,
// check first whether it can simply drop the word (rule A) before reaching
// for this map.
//
// This allowlist is honestly large — 22 entries, past the ~15 this test's
// spec flagged as worth a second look. All 22 fall into exactly two
// categories: the operator-only /internal/admin surface (Warden is the only
// reader) and ops-alert/log text (Slack/Alertmanager, or slog — never a
// customer response). Nothing here is reachable from a customer-facing route.
var orgWordingAllowlist = map[string]string{
	// --- operator-only /internal/admin surface (mounted only under
	// internalAdmin in cmd/server/main.go; Warden is the only reader) ---
	"failed to list organization billing":                                                        "log text, operator-only /internal/admin surface (admin.go)",
	"Failed to list organizations":                                                               "error body, operator-only /internal/admin surface (admin.go)",
	"failed to get organization billing":                                                         "log text, operator-only /internal/admin surface (admin.go)",
	"Failed to get organization billing":                                                         "error body, operator-only /internal/admin surface (admin.go)",
	"failed to list active organizations for broadcast":                                          "log text, operator-only /internal/admin surface (admin.go)",
	"failed to list organizations":                                                               "error body, operator-only /internal/admin surface (admin.go)",
	"broadcast: iris could not reach every organisation":                                         "log text, operator-only /internal/admin surface (admin.go)",
	"No such payment for this organization":                                                      "error body, operator-only /internal/admin surface (admin.go)",
	"opensource application decided with no organisation attached; no org_audit_log row written": "log text, operator-only /internal/admin surface (admin_opensource.go)",

	// --- ops-alert / log text: alerter.FireAsync Details/Title (paged over
	// Slack/Alertmanager) or slog, never rendered in an HTTP response body ---
	"Organization: %s\nOrphaned Mollie subscription: %s (manual compensation may be needed)\nError: %v":                                                                                                    "alert Details text (billing_handlers.go)",
	"Organization: %s\nOrphaned Mollie subscription: %s (manual compensation may be needed)\nThe previous subscription was canceled and the replacement created, but the DB apply rolled back.\nError: %v": "alert Details text (billing_handlers.go)",
	"Organization: %s\nOrphaned Mollie subscription: %s (manual compensation may be needed)\nThe previous subscription was canceled and the new one created, but the DB apply rolled back.\nError: %v":     "alert Details text (billing_handlers.go)",
	"Organization: %s\nSubscription: %s\nError: %s\nThe live subscription must be canceled manually before the org can be deleted.":                                                                        "alert Details text (billing_handlers.go)",
	"Organization: %s\nPayment: %s (paid %s)\nLive subscription: %s (last payment %s)\n\n":                                                                                                                 "alert Details text, Mollie webhook handler — never a customer response (billing_webhooks.go)",
	"Second first-payment for an already-subscribed organization":                                                                                                                                          "alert Title text, Mollie webhook handler (billing_webhooks.go)",
	"Organization: %s\nPayment: %s\nSuperseded subscription: %s (canceled)\n\n":                                                                                                                            "alert Details text, Mollie webhook handler (billing_webhooks.go)",
	"Organization: %s\nPlan: %s (%s)":                         "alert Details text, Mollie webhook handler (billing_webhooks.go)",
	"renewal payment for an organization with no billing row": "internal error text, Mollie webhook handler (billing_webhooks.go)",
	"Organization: %s\nPayment: %s\nPaying subscription: %s\nStored subscription: %s\nThe money is booked; the paying subscription is an ORPHAN still charging the mandate — cancel it at Mollie.": "alert Details text, Mollie webhook handler (billing_webhooks.go)",
	"Organization: %s\nPayment: %s\nAmount: €%.2f\nSubscription canceled, entitlements dropped to free.":                                                                                           "alert Details text, Mollie webhook handler (billing_webhooks.go)",
	"Organization: %s\nPayment: %s\nEvent: %s\nAttempts: %d\nError: %v":                                                                                                                            "alert Details text, Mollie webhook handler (billing_webhooks.go)",
	"user erasure: could not enumerate organizations":                                                                                                                                              "log text (user_erase.go)",
}

// pulse69ScanDirs locates internal/api (this file's own directory) and its
// sibling internal/permissions by the running test binary's own source path,
// never the working directory — a check keyed to the caller's cwd is exactly
// the kind of gate that is red or green depending on where `go test` was
// invoked from, which is not a property of the code.
func pulse69ScanDirs(t *testing.T) []string {
	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("could not resolve this test file's own path")
	}
	apiDir := filepath.Dir(thisFile)
	permissionsDir := filepath.Join(apiDir, "..", "permissions")
	if info, err := os.Stat(permissionsDir); err != nil || !info.IsDir() {
		t.Fatalf("expected internal/permissions next to internal/api at %s: %v", permissionsDir, err)
	}
	return []string{apiDir, permissionsDir}
}

func TestNoOrganizationOrWorkspaceWordingOutsideAllowlist(t *testing.T) {
	fset := token.NewFileSet()
	var violations []string

	for _, dir := range pulse69ScanDirs(t) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("read dir %s: %v", dir, err)
		}
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			path := filepath.Join(dir, name)
			f, err := parser.ParseFile(fset, path, nil, 0)
			if err != nil {
				t.Fatalf("parse %s: %v", path, err)
			}
			ast.Inspect(f, func(n ast.Node) bool {
				lit, ok := n.(*ast.BasicLit)
				if !ok || lit.Kind != token.STRING {
					return true
				}
				val, err := strconv.Unquote(lit.Value)
				if err != nil {
					// Not a literal this test can read as text (e.g. a raw
					// string with content unquote dislikes) — nothing this
					// test checks looks like that today, so this is
					// defensive, not expected to fire.
					return true
				}
				if !readsAsCustomerSentence(val) || !organizationOrWorkspaceWord.MatchString(val) {
					return true
				}
				if _, ok := orgWordingAllowlist[val]; ok {
					return true
				}
				pos := fset.Position(lit.Pos())
				violations = append(violations, fmt.Sprintf("%s:%d: %q", pos.Filename, pos.Line, val))
				return true
			})
		}
	}

	if len(violations) > 0 {
		sort.Strings(violations)
		t.Errorf("%d string literal(s) name an organization or a workspace and are not in the allowlist "+
			"(PULSE-69 rule A: say no container word where the sentence can do without one; \"team\" only on a "+
			"team-only surface):\n%s", len(violations), strings.Join(violations, "\n"))
	}
}
