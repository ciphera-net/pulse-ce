package main

import (
	"testing"

	"github.com/ciphera/pulse-backend/internal/pagerules"
)

// TestNormalizeTodayReproducesLiveIngest pins the two legacy shapes the audit found (§4): a raw
// id that predates auto-grouping (no query at all), and a full unstripped query string that
// predates the allowlist. Both must come out exactly as live ingest would store them today.
func TestNormalizeTodayReproducesLiveIngest(t *testing.T) {
	tests := []struct {
		name               string
		rules              []pagerules.Rule
		autoGroup          bool
		learned            []pagerules.LearnedDynamicParent
		allowedQueryParams []string
		sourcePath         string
		wantStored         string
		wantRawNil         bool
	}{
		{
			name:       "raw uuid, pre-auto-grouping — shape rules catch it",
			autoGroup:  true,
			sourcePath: "/sites/3dcf0448-ef33-407a-b1a9-92503d11f083",
			wantStored: "/sites/:id",
			wantRawNil: false,
		},
		{
			name:               "unstripped query string, pre-allowlist — the allowlist strips it",
			sourcePath:         "/page?foo=bar&token=abc123secret",
			allowedQueryParams: []string{"foo"},
			wantStored:         "/page?foo=bar",
			wantRawNil:         true,
		},
		{
			name:               "unstripped query string with nothing allowed",
			sourcePath:         "/page?token=abc123secret",
			allowedQueryParams: nil,
			wantStored:         "/page",
			wantRawNil:         true,
		},
		{
			name:       "trailing slash is trimmed like live ingest",
			sourcePath: "/about/",
			wantStored: "/about",
			wantRawNil: true,
		},
		{
			name:      "learned parent grouping applies too",
			autoGroup: true,
			learned: []pagerules.LearnedDynamicParent{
				{Template: "/sites/abcdefgh/visitors"},
			},
			sourcePath: "/sites/abcdefgh/visitors/YmlnZ2VzdC",
			wantStored: "/sites/abcdefgh/visitors/:id",
			wantRawNil: true,
		},
		{
			name:       "already-clean path is a no-op",
			sourcePath: "/pricing",
			wantStored: "/pricing",
			wantRawNil: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stored, raw, excluded := normalizeToday(tt.rules, tt.autoGroup, tt.learned, tt.allowedQueryParams, true /* collectPagePaths */, tt.sourcePath)
			if excluded {
				t.Fatalf("must not be excluded")
			}
			if stored != tt.wantStored {
				t.Errorf("stored = %q, want %q", stored, tt.wantStored)
			}
			if tt.wantRawNil && raw != nil {
				t.Errorf("raw = %q, want nil", *raw)
			}
			if !tt.wantRawNil && raw == nil {
				t.Error("raw = nil, want a value")
			}
		})
	}
}

// TestNormalizeTodayHandlesUnparsableInput proves the fallback path (an unparsable "URL" is
// treated as a bare path with no query, never panics).
func TestNormalizeTodayHandlesUnparsableInput(t *testing.T) {
	// * A raw control character makes url.Parse fail without a scheme/host to fall back on.
	stored, _, excluded := normalizeToday(nil, false, nil, nil, true /* collectPagePaths */, "/bad\x7fpath")
	if excluded {
		t.Fatal("must not be excluded")
	}
	if stored == "" {
		t.Fatal("must still produce a stored path")
	}
}

// TestNormalizeTodayCollectPagePathsGateRunsBeforeRules pins PULSE-128 adversarial review finding
// #2: internal/api/events.go ~970 sets storedPath = "/" BEFORE page rules run, not after, when a
// site has collect_page_paths off — so a rule matching "/" specifically must still fire for such a
// site, and a rule that would have matched the real path must NOT fire once the path has been
// replaced with "/".
func TestNormalizeTodayCollectPagePathsGateRunsBeforeRules(t *testing.T) {
	t.Run("an exclude rule matching / still fires when collection is off", func(t *testing.T) {
		rules := []pagerules.Rule{{Type: "exclude", Pattern: "/"}}
		stored, raw, excluded := normalizeToday(rules, false, nil, nil, false /* collectPagePaths */, "/checkout/secret-order-42")
		if !excluded {
			t.Fatalf("stored=%q raw=%v excluded=%v — an exclude rule on \"/\" must fire once collection is off and the path is replaced with \"/\"", stored, raw, excluded)
		}
	})

	t.Run("a rule matching the real path does not fire once collection is off", func(t *testing.T) {
		rules := []pagerules.Rule{{Type: "exclude", Pattern: "/checkout/*"}}
		stored, _, excluded := normalizeToday(rules, false, nil, nil, false /* collectPagePaths */, "/checkout/secret-order-42")
		if excluded {
			t.Fatalf("must not be excluded: the rule targets the real path, but collection-off means rules only ever see \"/\"")
		}
		if stored != "/" {
			t.Errorf("stored = %q, want \"/\" (the generic placeholder, same as live ingest)", stored)
		}
	})

	t.Run("collection on is unaffected", func(t *testing.T) {
		rules := []pagerules.Rule{{Type: "exclude", Pattern: "/checkout/*"}}
		_, _, excluded := normalizeToday(rules, false, nil, nil, true /* collectPagePaths */, "/checkout/secret-order-42")
		if !excluded {
			t.Fatalf("must be excluded when collection is on and the rule matches the real path")
		}
	})
}
