package api

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
)

// TestMapPublicStatsUnmeasuredSerializesAsZero pins the F11 boundary on the
// 24-month contract: the internal averages are nullable (nil = not measured),
// but /api/public/v1 has ALWAYS published 0 for those cases and its wire shape
// is additive-only frozen — a value flipping from 0 to null breaks typed
// clients. zeroWhenUnmeasured is the only thing standing between the internal
// model and the contract; the review round proved a no-op mutation of it
// survived the entire suite.
//
// The assertion is on the SERIALIZED BYTES, not the struct: the contract is
// the JSON.
//
// MUTATION CHECK: make zeroWhenUnmeasured pass nil through (return p) and
// every "0" here becomes "null" — red.
func TestMapPublicStatsUnmeasuredSerializesAsZero(t *testing.T) {
	// One visitor, one pageview, nothing measured — all four averages nil.
	stats := database.Stats{Visitors: 1, Pageviews: 1}

	raw, err := json.Marshal(MapPublicStats(stats))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	body := string(raw)
	for _, field := range []string{"bounce_rate", "avg_duration", "avg_scroll_depth", "avg_visible_duration"} {
		if strings.Contains(body, `"`+field+`":null`) {
			t.Errorf("%s serialized as null — the public contract has always published 0 for an unmeasured value; nil must be converted at this boundary", field)
		}
		if !strings.Contains(body, `"`+field+`":0`) {
			t.Errorf("%s missing or non-zero in %s, want 0", field, body)
		}
	}

	// Measured values pass through unchanged (and are not aliased to the input).
	v := 61.5
	stats2 := database.Stats{Visitors: 9, Pageviews: 12, AvgDuration: &v}
	mapped2 := MapPublicStats(stats2)
	if mapped2.AvgDuration == nil || *mapped2.AvgDuration != 61.5 {
		t.Fatalf("measured avg_duration = %v, want 61.5", mapped2.AvgDuration)
	}
	*mapped2.AvgDuration = 999
	if *stats2.AvgDuration != 61.5 {
		t.Errorf("MapPublicStats aliased the caller's pointer — mutating the mapped value changed the input")
	}
}
