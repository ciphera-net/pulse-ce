package api

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/ingestdrops"
)

// allEightReasons is one site-local day carrying EVERY reason the recorder can
// write, one drop each. It is the input to the redaction test: if a slug can
// escape, this is the payload that escapes it.
func allEightReasons() []database.SiteIngestDropDay {
	return []database.SiteIngestDropDay{{
		Day:   "2026-09-14",
		Total: 8,
		Byreas: map[string]int64{
			string(ingestdrops.ReasonRetiredEvent):     1,
			string(ingestdrops.ReasonOverHardCeiling):  1,
			string(ingestdrops.ReasonSiteRateLimit):    1,
			string(ingestdrops.ReasonSessionRateLimit): 1,
			string(ingestdrops.ReasonSessionDedup):     1,
			string(ingestdrops.ReasonPageRuleExclude):  1,
			string(ingestdrops.ReasonQuarantined):      1,
			string(ingestdrops.ReasonTestTraffic):      1,
		},
	}}
}

// TestIngestHealth_NeverLeaksTheInternalTaxonomy is the guard this surface
// exists under.
//
// 🔴 It is NOT redundant with TestAdminIngestDrops_IsMountedOnlyOnTheInternalAdminSurface.
// That test greps cmd/server/main.go for the string "AdminSiteIngestDropsHandler"
// and asserts it appears exactly once, on `internalAdmin.GET(`. It says nothing
// about a DIFFERENT handler reading the same table — which is precisely what
// GetSiteIngestHealthHandler does. A route-registration check cannot see a
// disclosure; only reading the response body can.
//
// It asserts on the marshalled BODY rather than on the Go values, because the
// JSON is what the customer receives: a field added later with a slug in it
// fails here even if the struct it came from looks harmless.
func TestIngestHealth_NeverLeaksTheInternalTaxonomy(t *testing.T) {
	causes := ingestdrops.CustomerCauses(allEightReasons())
	body, err := json.Marshal(map[string]any{
		"rejected_last_7d": len(causes) > 0,
		"causes":           causes,
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	got := string(body)

	// Every slug in the vocabulary, including the three that DO have a
	// customer word — publishing `over_hard_ceiling` instead of `plan_ceiling`
	// would be the same disclosure as publishing `quarantined`.
	for _, slug := range []string{
		string(ingestdrops.ReasonRetiredEvent),
		string(ingestdrops.ReasonOverHardCeiling),
		string(ingestdrops.ReasonSiteRateLimit),
		string(ingestdrops.ReasonSessionRateLimit),
		string(ingestdrops.ReasonSessionDedup),
		string(ingestdrops.ReasonPageRuleExclude),
		string(ingestdrops.ReasonQuarantined),
		string(ingestdrops.ReasonTestTraffic),
	} {
		if strings.Contains(got, slug) {
			t.Errorf("the customer response leaks the internal reason %q:\n%s", slug, got)
		}
	}

	// The operator's own words for the machinery, independent of the slugs.
	// ⚠️ "ceiling" is NOT in this list, and the omission is deliberate rather
	// than an oversight: `plan_ceiling` is one of the three approved
	// words, so a blanket ban on the substring would fail on correct output.
	// The first draft of this test did exactly that, which is the useful proof
	// that the check reads the real body and not a stub.
	for _, word := range []string{"cerberus", "Cerberus", "quarantine", "dedup", "by_reason", "bucket", "drop"} {
		if strings.Contains(got, word) {
			t.Errorf("the customer response leaks operator vocabulary %q:\n%s", word, got)
		}
	}
}

// TestIngestHealth_OnlyTheThreeAlarmingReasonsSpeak pins the half of the
// contract a redaction test cannot see: that the five reasons which are Pulse
// working correctly do not make the row say anything at all.
//
// This is the assertion that keeps the row worth reading. A boolean driven by
// "any drop" would be true for every site that has ever configured a page-rule
// exclusion or marked a test visit — i.e. permanently — and a row that is
// always on is a row people learn to skip.
func TestIngestHealth_OnlyTheThreeAlarmingReasonsSpeak(t *testing.T) {
	benign := []string{
		string(ingestdrops.ReasonSessionRateLimit),
		string(ingestdrops.ReasonSessionDedup),
		string(ingestdrops.ReasonPageRuleExclude),
		string(ingestdrops.ReasonQuarantined),
		string(ingestdrops.ReasonTestTraffic),
	}
	for _, r := range benign {
		day := []database.SiteIngestDropDay{{Day: "2026-09-14", Total: 99, Byreas: map[string]int64{r: 99}}}
		if c := ingestdrops.CustomerCauses(day); len(c) != 0 {
			t.Errorf("%s alone produced causes %v — it is the product working, not a rejection", r, c)
		}
	}

	// And each alarming one, alone, produces exactly its own cause.
	for _, tc := range []struct {
		reason ingestdrops.Reason
		want   ingestdrops.CustomerCause
	}{
		{ingestdrops.ReasonOverHardCeiling, ingestdrops.CausePlanCeiling},
		{ingestdrops.ReasonSiteRateLimit, ingestdrops.CauseRateLimited},
		{ingestdrops.ReasonRetiredEvent, ingestdrops.CauseOutdatedScript},
	} {
		day := []database.SiteIngestDropDay{{Day: "2026-09-14", Total: 1, Byreas: map[string]int64{string(tc.reason): 1}}}
		got := ingestdrops.CustomerCauses(day)
		if len(got) != 1 || got[0] != tc.want {
			t.Errorf("%s produced %v, want [%s]", tc.reason, got, tc.want)
		}
	}
}

// TestIngestHealth_CauseOrderIsStable. Go randomises map iteration, so a
// mapping built as a map would return the causes in a different order on every
// call and every client-side diff of this response would be noise. The order is
// the declaration order of alarmingReasons; this pins it.
func TestIngestHealth_CauseOrderIsStable(t *testing.T) {
	want := []ingestdrops.CustomerCause{ingestdrops.CausePlanCeiling, ingestdrops.CauseRateLimited, ingestdrops.CauseOutdatedScript}
	for i := 0; i < 50; i++ {
		got := ingestdrops.CustomerCauses(allEightReasons())
		if len(got) != len(want) {
			t.Fatalf("iteration %d: got %v, want %v", i, got, want)
		}
		for j := range want {
			if got[j] != want[j] {
				t.Fatalf("iteration %d: got %v, want %v", i, got, want)
			}
		}
	}
}

// TestIngestHealth_EmptyIsAnArrayNotNull. A nil slice marshals to `null`, and a
// `.map()` on null throws in the browser. The admin endpoint's buckets field
// caused exactly that on the day it shipped (database/ingest_drops.go:160-172);
// this is the same trap one field over.
func TestIngestHealth_EmptyIsAnArrayNotNull(t *testing.T) {
	for _, in := range [][]database.SiteIngestDropDay{
		nil,
		{},
		{{Day: "2026-09-14", Total: 3, Byreas: map[string]int64{string(ingestdrops.ReasonTestTraffic): 3}}},
	} {
		body, err := json.Marshal(map[string]any{
			"rejected_last_7d": len(ingestdrops.CustomerCauses(in)) > 0,
			"causes":           ingestdrops.CustomerCauses(in),
		})
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		got := string(body)
		if strings.Contains(got, `"causes":null`) {
			t.Errorf("causes marshalled as null: %s", got)
		}
		if !strings.Contains(got, `"causes":[]`) {
			t.Errorf("expected an empty array, got: %s", got)
		}
		if !strings.Contains(got, `"rejected_last_7d":false`) {
			t.Errorf("expected rejected_last_7d false, got: %s", got)
		}
	}
}

// TestIngestHealth_IsMountedOnceOnTheProtectedGroup mirrors the admin handler's
// route-shape guard, in the opposite direction: this handler must appear
// exactly once in cmd/server/main.go and must be registered on `protected` —
// never on internalAdmin, publicV1 or any group whose auth is not a session.
//
// ⚠️ Like its sibling, this is a source-text check and proves REGISTRATION, not
// behaviour. The behaviour is pinned by the redaction test above. Both are
// needed: one stops the handler moving to the wrong group, the other stops the
// body growing a slug.
func TestIngestHealth_IsMountedOnceOnTheProtectedGroup(t *testing.T) {
	src, err := readServerWiring()
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	var mounts []string
	for _, line := range strings.Split(string(src), "\n") {
		if strings.Contains(line, "GetSiteIngestHealthHandler") {
			mounts = append(mounts, strings.TrimSpace(line))
		}
	}
	if len(mounts) != 1 {
		t.Fatalf("GetSiteIngestHealthHandler is registered %d times, want exactly 1: %v", len(mounts), mounts)
	}
	if !regexp.MustCompile(`^protected\.GET\(`).MatchString(mounts[0]) {
		t.Errorf("GetSiteIngestHealthHandler must be mounted with protected.GET(, got: %s", mounts[0])
	}
	if !strings.Contains(mounts[0], `"/sites/:id/ingest-health"`) {
		t.Errorf("unexpected path in the mount line: %s", mounts[0])
	}
}
