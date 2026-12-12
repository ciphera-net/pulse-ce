//go:build !community

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/sitefleet"
)

// The operator's sites route. No database: the view is sitefleet.BuildOverview's, tested there; this pins the route's
// answer, its auth and its mount.

type sitesSource struct {
	fail bool
}

func (s *sitesSource) ListAdminSiteRows(context.Context) ([]database.AdminSiteRow, error) {
	if s.fail {
		return nil, errors.New("database down")
	}
	team := "11111111-1111-4111-8111-111111111111"
	last := time.Now().Add(-time.Hour)
	return []database.AdminSiteRow{{ID: "33333333-3333-4333-8333-333333333333", Domain: "harbour.example",
		DisplayDomain: "harbour.example", OrganizationID: &team, CreatedAt: time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC),
		FirstEventAt: &last, LastEventAt: &last}}, nil
}
func (s *sitesSource) ListAdminSiteMonitors(context.Context) ([]database.AdminSiteMonitor, error) {
	return []database.AdminSiteMonitor{{ID: "44444444-4444-4444-8444-444444444444", SiteID: "33333333-3333-4333-8333-333333333333",
		Enabled: true, LastStatus: "up"}}, nil
}
func (s *sitesSource) ListAdminSitePerformance(context.Context) ([]database.AdminSitePerformance, error) {
	return nil, nil
}
func (s *sitesSource) GetOrganizationsByIDs(context.Context, []string) (map[string]database.OrganizationDirectoryRow, error) {
	return map[string]database.OrganizationDirectoryRow{"11111111-1111-4111-8111-111111111111": {Name: "Harbour Notes"}}, nil
}

func sitesRouter(src *sitesSource) *gin.Engine {
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{InternalSecretWarden: testInternalSecret, InternalSecretID: "the-id-service-secret"}
	r := gin.New()
	g := r.Group("/internal")
	g.Use(InternalAuthMiddleware(cfg))
	ga := g.Group("/admin", RequireInternalCaller("admin", InternalCallerWarden))
	ga.GET("/sites", AdminSitesHandler(src))
	return r
}

func getSites(r *gin.Engine, secret string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/internal/admin/sites", nil)
	if secret != "" {
		req.Header.Set("X-Internal-Secret", secret)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// TestAdminSites_AnswersTheOverview: Warden's key reads every site with its team, install state and monitors; with no
// ClickHouse reader configured (as here, and on staging) the events read null and the answer says why, never 0; a
// failed read is a 500 with a sentence, never a partial list.
func TestAdminSites_AnswersTheOverview(t *testing.T) {
	w := getSites(sitesRouter(&sitesSource{}), testInternalSecret)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	var got struct {
		Events struct {
			Basis string `json:"basis"`
			Error string `json:"error"`
		} `json:"events"`
		Counts struct {
			Sites     int `json:"sites"`
			Receiving int `json:"receiving"`
		} `json:"counts"`
		Sites []struct {
			Domain           string  `json:"domain"`
			OrganizationName *string `json:"organization_name"`
			InstallStatus    string  `json:"install_status"`
			Uptime           struct {
				State    string            `json:"state"`
				Monitors []json.RawMessage `json:"monitors"`
			} `json:"uptime"`
			Performance struct {
				Mobile *json.RawMessage `json:"mobile"`
			} `json:"performance"`
			EventsThisMonth *int64 `json:"events_this_month"`
		} `json:"sites"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Counts.Sites != 1 || got.Counts.Receiving != 1 || len(got.Sites) != 1 {
		t.Fatalf("answer %s", w.Body.String())
	}
	s := got.Sites[0]
	if s.Domain != "harbour.example" || s.OrganizationName == nil || *s.OrganizationName != "Harbour Notes" ||
		s.InstallStatus != "active" || s.Uptime.State != "up" || len(s.Uptime.Monitors) != 1 || s.Performance.Mobile != nil {
		t.Errorf("site %+v", s)
	}
	if s.EventsThisMonth != nil || got.Events.Error != sitefleet.EventsNotConfigured || got.Events.Basis != "utc_calendar_month" {
		t.Errorf("events %v, error %q, basis %q; with no ClickHouse reader the month is not counted and the answer says so",
			s.EventsThisMonth, got.Events.Error, got.Events.Basis)
	}

	w = getSites(sitesRouter(&sitesSource{fail: true}), testInternalSecret)
	if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "could not be read") || strings.Contains(w.Body.String(), "database down") {
		t.Errorf("failure: %d %s; want a 500 with the route's sentence and not the cause", w.Code, w.Body.String())
	}
}

// TestAdminSites_IsWardensAlone: no key, 401; another caller's key (ciphera-id's), 403; Warden's, 200.
func TestAdminSites_IsWardensAlone(t *testing.T) {
	r := sitesRouter(&sitesSource{})
	for _, c := range []struct {
		name   string
		secret string
		want   int
	}{{"no key", "", http.StatusUnauthorized}, {"a wrong key", "not-a-key", http.StatusUnauthorized},
		{"another caller's key", "the-id-service-secret", http.StatusForbidden}, {"Warden's key", testInternalSecret, http.StatusOK}} {
		if w := getSites(r, c.secret); w.Code != c.want {
			t.Errorf("%s: %d, want %d", c.name, w.Code, c.want)
		}
	}
}

// TestAdminSites_IsMountedOnlyOnTheInternalAdminSurface reads main.go: one mount, on internalAdmin, GET; a comment
// naming the handler does not count as a mount.
func TestAdminSites_IsMountedOnlyOnTheInternalAdminSurface(t *testing.T) {
	src, err := readServerWiring()
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	code := regexp.MustCompile(`(?s)/\*.*?\*/`).ReplaceAllString(string(src), "")
	code = regexp.MustCompile(`(?m)^\s*//.*$`).ReplaceAllString(code, "")
	var mounts []string
	for _, line := range strings.Split(code, "\n") {
		if strings.Contains(line, "AdminSitesHandler") {
			mounts = append(mounts, strings.TrimSpace(line))
		}
	}
	if len(mounts) != 1 {
		t.Fatalf("AdminSitesHandler must be mounted exactly once, found %d: %v", len(mounts), mounts)
	}
	if !regexp.MustCompile(`^internalAdmin\.GET\("/sites", api\.AdminSitesHandler\(db\)\)$`).MatchString(mounts[0]) {
		t.Errorf("mounted outside internalAdmin, or with the wrong verb or path:\n  %s", mounts[0])
	}
}
