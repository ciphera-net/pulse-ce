package features

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/metrics"
)

func TestOptInsNilAndZeroAreEmpty(t *testing.T) {
	var nilSet *OptIns
	if nilSet.Has("org-1") {
		t.Error("a nil set has a team")
	}
	nilSet.Set("org-1", true) // must not panic
	var zero OptIns
	if zero.Has("org-1") || zero.Has("") {
		t.Error("the zero set has a team")
	}
	zero.Set("", true)
	if zero.Has("") {
		t.Error("an empty team id was recorded")
	}
}

func TestOptInsSetAddsAndRemovesOneTeam(t *testing.T) {
	var o OptIns
	o.replace([]string{"org-1", "org-2"})
	o.Set("org-3", true)
	o.Set("org-1", false)
	for id, want := range map[string]bool{"org-1": false, "org-2": true, "org-3": true, "org-4": false} {
		if got := o.Has(id); got != want {
			t.Errorf("Has(%s) = %v, want %v", id, got, want)
		}
	}
	if got := testutil.ToFloat64(metrics.FeatureBetaTeams); got != 2 {
		t.Errorf("pulse_feature_beta_teams = %v, want 2", got)
	}
}

// Concurrent switches must all land: Set is copy-on-write with a compare-and-swap, so no write is lost
// to another one that raced it.
func TestOptInsConcurrentSetsAllLand(t *testing.T) {
	var o OptIns
	var wg sync.WaitGroup
	ids := []string{"a", "b", "c", "d", "e", "f", "g", "h"}
	for _, id := range ids {
		wg.Add(1)
		go func(id string) { defer wg.Done(); o.Set(id, true) }(id)
	}
	wg.Wait()
	for _, id := range ids {
		if !o.Has(id) {
			t.Errorf("Has(%s) = false after a concurrent Set", id)
		}
	}
}

// A failed read keeps the set it has and is counted; the next good read replaces it.
func TestOptInsRunKeepsTheLastSetOnAFailedRead(t *testing.T) {
	var mu sync.Mutex
	answers := []struct {
		ids []string
		err error
	}{
		{[]string{"org-1"}, nil},
		{nil, errors.New("database unreachable")},
		{[]string{"org-2"}, nil},
	}
	calls := 0
	load := func(context.Context) ([]string, error) {
		mu.Lock()
		defer mu.Unlock()
		a := answers[min(calls, len(answers)-1)]
		calls++
		return a.ids, a.err
	}
	wait := func(cond func() bool, what string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for !cond() {
			if time.Now().After(deadline) {
				t.Fatalf("timed out waiting for %s", what)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	errorsBefore := testutil.ToFloat64(metrics.FeatureBetaRefreshErrorsTotal)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var o OptIns
	done := make(chan struct{})
	go func() { o.Run(ctx, load, 20*time.Millisecond); close(done) }()

	wait(func() bool { return o.Has("org-1") }, "the first read")
	wait(func() bool { return testutil.ToFloat64(metrics.FeatureBetaRefreshErrorsTotal) > errorsBefore }, "the failed read to be counted")
	if !o.Has("org-1") {
		t.Error("a failed read emptied the set")
	}
	wait(func() bool { return o.Has("org-2") && !o.Has("org-1") }, "the next good read to replace the set")
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop when its context ended")
	}
}

func TestSubjectContextCarriesBetaFeaturesOnlyForAnOptedInTeam(t *testing.T) {
	var o OptIns
	o.Set("org-1", true)
	if got := subjectContext(Subject{UserID: "u", OrganizationID: "org-1"}, &o).Properties[BetaFeaturesField]; got != "true" {
		t.Errorf("opted-in team: %s = %q, want \"true\"", BetaFeaturesField, got)
	}
	if _, ok := subjectContext(Subject{UserID: "u", OrganizationID: "org-2"}, &o).Properties[BetaFeaturesField]; ok {
		t.Errorf("another team carries %s", BetaFeaturesField)
	}
	if p := subjectContext(Subject{UserID: "u"}, &o).Properties; p != nil {
		t.Errorf("no team, yet properties %v", p)
	}
	if got := subjectContext(Subject{OrganizationID: "org-1"}, nil).Properties[OrgIDField]; got != "org-1" {
		t.Errorf("with no opt-in set the team is still sent as %s, got %q", OrgIDField, got)
	}
}
