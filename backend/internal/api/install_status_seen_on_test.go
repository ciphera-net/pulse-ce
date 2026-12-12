package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/sitesightings"
	"github.com/gin-gonic/gin"
)

// installStatusFake is the install status' store: one site, and the hosts its tag was seen on.
type installStatusFake struct {
	site      *database.Site
	sightings []database.ScriptSighting
	err       error
	asked     []time.Time
}

func (f *installStatusFake) GetSiteByID(_ context.Context, id string) (*database.Site, error) {
	if f.site == nil || f.site.ID != id {
		return nil, nil
	}
	cp := *f.site
	return &cp, nil
}

func (f *installStatusFake) ListScriptSightings(_ context.Context, _ string, since time.Time) ([]database.ScriptSighting, error) {
	f.asked = append(f.asked, since)
	return f.sightings, f.err
}

func getInstallStatus(t *testing.T, store *installStatusFake, org, siteID string) (int, map[string]json.RawMessage) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(setOrg(org))
	r.GET("/sites/:id/install-status", GetSiteInstallStatusHandler(store))
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/sites/"+siteID+"/install-status", nil))
	var body map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("install status body is not JSON (%d): %s", w.Code, w.Body.String())
	}
	return w.Code, body
}

// * The install status says where the site's tracking script ran while its visits were refused (seen_on): the hosts
// * of the last 30 days as the store has them, most recently seen first, without those inside the site's own address
// * tree today, each with its kind, its window and its count and nothing else. An empty list when there is nothing;
// * null when the look failed, which is a different answer, and the status itself is still given then.
// *
// * MUTATION CHECK: answer an empty list when the read fails and the null case goes red; drop the tree filter and
// * the site's own subdomain is listed; ask the store for another window than 30 days and the cutoff goes red; put
// * the site id (or any other field) into a row and the key check goes red.
func TestInstallStatusSaysWhereTheScriptWasSeen(t *testing.T) {
	const org, siteID = "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"
	orgID := org
	now := time.Now().UTC().Truncate(time.Second)
	store := &installStatusFake{
		site: &database.Site{ID: siteID, OrganizationID: &orgID, Domain: "example.com", SiteKey: "0123456789abcdef"},
		sightings: []database.ScriptSighting{
			{SiteID: siteID, Host: "example.org", Kind: database.SightingKindOther, FirstSeenAt: now.Add(-time.Hour), LastSeenAt: now, Events: 7},
			{SiteID: siteID, Host: "shop.example.com", Kind: database.SightingKindOther, FirstSeenAt: now.Add(-2 * time.Hour), LastSeenAt: now.Add(-time.Minute), Events: 3},
			{SiteID: siteID, Host: "localhost", Kind: database.SightingKindLocal, FirstSeenAt: now.Add(-3 * time.Hour), LastSeenAt: now.Add(-time.Hour), Events: 1},
		},
	}

	before := time.Now()
	code, body := getInstallStatus(t, store, org, siteID)
	if code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	for _, key := range []string{"install_status", "first_event_at", "last_event_at", "seen_on"} {
		if _, ok := body[key]; !ok {
			t.Errorf("the answer has no %q: %v", key, body)
		}
	}
	var seen []map[string]json.RawMessage
	if err := json.Unmarshal(body["seen_on"], &seen); err != nil {
		t.Fatalf("seen_on is not a list: %s", body["seen_on"])
	}
	if len(seen) != 2 || string(seen[0]["host"]) != `"example.org"` || string(seen[1]["host"]) != `"localhost"` {
		t.Fatalf("seen_on = %s, want example.org then localhost (shop.example.com is inside the site's own tree)", body["seen_on"])
	}
	if string(seen[0]["kind"]) != `"other"` || string(seen[1]["kind"]) != `"local"` || string(seen[0]["events"]) != "7" {
		t.Errorf("seen_on rows carry the wrong kind or count: %s", body["seen_on"])
	}
	for _, row := range seen {
		if len(row) != 5 {
			t.Errorf("a seen_on row has %d key(s), want host, kind, first_seen_at, last_seen_at, events and nothing else: %v", len(row), row)
		}
		for _, key := range []string{"host", "kind", "first_seen_at", "last_seen_at", "events"} {
			if _, ok := row[key]; !ok {
				t.Errorf("a seen_on row has no %q: %v", key, row)
			}
		}
	}
	if strings.Contains(string(body["seen_on"]), siteID) {
		t.Errorf("seen_on names the site id: %s", body["seen_on"])
	}
	// * The store was asked for the recorder's own retention, to the second.
	if len(store.asked) != 1 {
		t.Fatalf("the store was asked %d time(s)", len(store.asked))
	}
	if cutoff := store.asked[0]; cutoff.Before(before.Add(-sitesightings.Retention-time.Second)) || cutoff.After(time.Now().Add(-sitesightings.Retention+time.Second)) {
		t.Errorf("the store was asked for hosts seen since %v, want 30 days before now", cutoff)
	}

	// * Nothing seen: an empty list, never null.
	store.sightings = nil
	if _, body = getInstallStatus(t, store, org, siteID); string(body["seen_on"]) != "[]" {
		t.Errorf("with nothing seen seen_on = %s, want []", body["seen_on"])
	}

	// * The read failed: null, and the status is still answered.
	store.err = errors.New("connection refused")
	code, body = getInstallStatus(t, store, org, siteID)
	if code != http.StatusOK || string(body["seen_on"]) != "null" || string(body["install_status"]) != `"never_installed"` {
		t.Errorf("with the read failing: %d, seen_on %s, install_status %s; want 200, null and the status", code, body["seen_on"], body["install_status"])
	}
}

// * The hosts are the site's team's to see, like the status: a member of another team is refused before anything is
// * read.
// *
// * MUTATION CHECK: read the sightings before the access check and the store's count goes red.
func TestInstallStatusSeenOnIsForTheSitesTeamOnly(t *testing.T) {
	const org, siteID = "11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"
	orgID := org
	store := &installStatusFake{
		site:      &database.Site{ID: siteID, OrganizationID: &orgID, Domain: "example.com"},
		sightings: []database.ScriptSighting{{SiteID: siteID, Host: "example.org", Kind: database.SightingKindOther, Events: 1}},
	}
	code, body := getInstallStatus(t, store, "33333333-3333-4333-8333-333333333333", siteID)
	if code != http.StatusForbidden {
		t.Fatalf("another team's member got %d, want 403", code)
	}
	if _, ok := body["seen_on"]; ok || len(store.asked) != 0 {
		t.Errorf("another team's member was answered seen_on (%v) or the hosts were read (%d)", ok, len(store.asked))
	}
}
