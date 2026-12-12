package database_test

import (
	"encoding/json"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
)

// TestParsedLearnedDynamicParentsMalformedJSON pins PULSE-128 adversarial review finding #5: a
// corrupted sites.learned_dynamic_parents value (a hand-edited row, a partial write, anything
// that is not valid JSON for the type) must degrade to "no learned parents" rather than panic or
// propagate an unmarshal error into the ingest hot path that calls this inline on every request
// (internal/api/events.go's site.ParsedLearnedDynamicParents() call). Nil is the same fallback an
// empty/absent column already produces, so a caller cannot distinguish "never learned anything"
// from "the column is corrupt" — which is the point: either way, grouping simply does not apply
// this pass, and nothing else about the request fails.
//
// See TestCreateEventHandler_MalformedLearnedDynamicParents_StillStoresEvent in internal/api for
// the other half of this finding: that ingest actually relies on this fallback end to end.
func TestParsedLearnedDynamicParentsMalformedJSON(t *testing.T) {
	site := &database.Site{LearnedDynamicParents: json.RawMessage(`{not valid json`)}
	if got := site.ParsedLearnedDynamicParents(); got != nil {
		t.Fatalf("got %+v, want nil for malformed JSON", got)
	}
}
