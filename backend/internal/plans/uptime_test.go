package plans

import (
	"reflect"
	"testing"

	"github.com/ciphera/pulse-backend/internal/edition"
)

// TestUptimeLimits pins R33 (07-12-2026) and R40 (09-12-2026) for every plan id the plans package knows, no plan at
// all, and an unknown id.
//
// MUST FAIL ON: a free-side plan getting a second place, more than one place a check, or a one-minute interval; a
// business-side plan (the granted ones included) getting free's numbers, fewer than the five places, or more than
// three a check; an unknown id falling to an uncapped or a free answer.
func TestUptimeLimits(t *testing.T) {
	if edition.IsCommunity() {
		t.Skip("the Community Edition sells no plans")
	}
	type limits struct {
		checks    int
		places    []string
		maxPlaces int
		interval  int
	}
	free := limits{3, []string{"gva"}, 1, 300}
	business := limits{10, []string{"gva", "fra", "lon", "iad", "sin"}, 3, 60}
	cases := map[string]bool{ // plan id: on free's side
		"": true, "free": true, "solo": true,
		"business": false, "team": false, "pioneer": false, "opensource": false, "startups": false, "nonprofit": false,
		"price_1Legacy": false,
	}
	for id := range planOrder {
		if _, ok := cases[id]; !ok {
			t.Errorf("plan id %q is known to the plans package but not pinned here", id)
		}
	}
	for id, onFree := range cases {
		want := business
		if onFree {
			want = free
		}
		if got := UptimeChecksPerSite(id); got != want.checks {
			t.Errorf("UptimeChecksPerSite(%q) = %d, want %d", id, got, want.checks)
		}
		if got := UptimePlaces(id); !reflect.DeepEqual(got, want.places) {
			t.Errorf("UptimePlaces(%q) = %v, want %v", id, got, want.places)
		}
		if got := UptimeMaxPlaces(id); got != want.maxPlaces {
			t.Errorf("UptimeMaxPlaces(%q) = %d, want %d", id, got, want.maxPlaces)
		}
		if got := UptimeMinIntervalSeconds(id); got != want.interval {
			t.Errorf("UptimeMinIntervalSeconds(%q) = %d, want %d", id, got, want.interval)
		}
	}
}

// TestUptimePlaces_ReturnsACopy: a caller that changes the slice it was given must not change the next answer.
func TestUptimePlaces_ReturnsACopy(t *testing.T) {
	got := UptimePlaces("business")
	got[0] = "changed"
	if UptimePlaceIDs[0] != UptimePlaceGeneva || UptimePlaces("business")[0] != UptimePlaceGeneva {
		t.Fatalf("UptimePlaces handed out the package's own slice")
	}
}

// TestUptimeWorkerPlaces: the workers' places are every place but Geneva, in the dashboard's order.
//
// MUST FAIL ON: Geneva given a worker (its checks are the cluster's); a place with no worker, or a worker with no place.
func TestUptimeWorkerPlaces(t *testing.T) {
	if !reflect.DeepEqual(append([]string{UptimePlaceGeneva}, UptimeWorkerPlaceIDs...), UptimePlaceIDs) {
		t.Fatalf("UptimeWorkerPlaceIDs %v is not UptimePlaceIDs %v without Geneva", UptimeWorkerPlaceIDs, UptimePlaceIDs)
	}
}
