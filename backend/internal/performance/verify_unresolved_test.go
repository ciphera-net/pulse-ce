package performance

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/ciphera/pulse-backend/internal/installcheck"
)

// TestAnUnresolvedNameIsAnUnreachableHomepage (R91, 10-12-2026): the runner answers a check of a name that does not
// resolve with evidence (runner/verify-page.mjs, unresolvedEvidence: the fixture below, which the runner's own test holds
// it to) instead of refusing it. Verify hands that evidence over as an answer, never an error, and installcheck reads
// it as a homepage that gave no answer: the page step fails as unreachable, which the dashboard words "Your homepage
// didn't answer", and the check tries the address's twin.
//
// MUTATION CHECK: let Verify treat the evidence as an error, or let Evaluate read an empty status with an error as an
// error status, and this goes red.
func TestAnUnresolvedNameIsAnUnreachableHomepage(t *testing.T) {
	fixture, err := os.ReadFile("../installcheck/testdata/unreachable.json")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"evidence":` + string(fixture) + `}`))
	}))
	defer srv.Close()

	raw, err := NewRunner(srv.URL, "t").Verify(context.Background(), "https://no-such-name.example")
	if err != nil {
		t.Fatalf("Verify: %v; want the evidence, not an error", err)
	}
	ev, err := installcheck.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !installcheck.Unanswered(ev) {
		t.Error("the evidence of an unresolved name is not read as no answer: the check would not try the twin")
	}
	res := installcheck.Evaluate(ev, "no-such-name.example", "")
	if res.Passed || len(res.Steps) == 0 || res.Steps[0].Key != installcheck.StepPage ||
		res.Steps[0].Cause != installcheck.CauseUnreachable || res.Steps[0].Reason != "net::ERR_NAME_NOT_RESOLVED" {
		t.Errorf("steps %+v; want the page step failed as unreachable, for the name that did not resolve", res.Steps)
	}
}
