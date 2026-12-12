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
)

// The operator's inactivity route. No database: the overview is inactivedeletion.BuildOverview's, tested there; this
// pins the route's answer, its auth and its mount.

type inactivitySource struct {
	fail bool
}

func (s *inactivitySource) ListInactivityRows(context.Context) ([]database.InactivityRow, error) {
	if s.fail {
		return nil, errors.New("database down")
	}
	return []database.InactivityRow{{OrganizationID: "11111111-1111-4111-8111-111111111111",
		CreatedAt: time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC), Members: 1}}, nil
}
func (s *inactivitySource) ListOpenInactivityEpisodes(context.Context) ([]database.InactivityEpisode, error) {
	return nil, nil
}
func (s *inactivitySource) ListInactivityMemberFacts(context.Context) ([]database.InactivityMemberFact, error) {
	return []database.InactivityMemberFact{{OrganizationID: "11111111-1111-4111-8111-111111111111",
		UserID: "22222222-2222-4222-8222-222222222222"}}, nil
}
func (s *inactivitySource) GetInactivityHistory(context.Context) (database.InactivityHistory, error) {
	return database.InactivityHistory{}, nil
}
func (s *inactivitySource) GetOrganizationsByIDs(context.Context, []string) (map[string]database.OrganizationDirectoryRow, error) {
	return map[string]database.OrganizationDirectoryRow{"11111111-1111-4111-8111-111111111111": {Name: "Northwind Studio"}}, nil
}

func inactivityRouter(src *inactivitySource) *gin.Engine {
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{InternalSecretWarden: testInternalSecret, InternalSecretID: "the-id-service-secret"}
	r := gin.New()
	g := r.Group("/internal")
	g.Use(InternalAuthMiddleware(cfg))
	ga := g.Group("/admin", RequireInternalCaller("admin", InternalCallerWarden))
	ga.GET("/inactivity", AdminInactivityHandler(src, nil))
	return r
}

func getInactivity(r *gin.Engine, secret string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/internal/admin/inactivity", nil)
	if secret != "" {
		req.Header.Set("X-Internal-Secret", secret)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// TestAdminInactivity_AnswersTheOverview: Warden's key reads every workspace with its members and the rule's numbers;
// with no flag set the rule reads as stopped (fail closed); a failed read is a 500 with a sentence, never a partial
// list.
func TestAdminInactivity_AnswersTheOverview(t *testing.T) {
	w := getInactivity(inactivityRouter(&inactivitySource{}), testInternalSecret)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	var got struct {
		Acting    bool   `json:"acting"`
		StoppedBy string `json:"stopped_by"`
		Rule      struct {
			WarnAfterDays   int `json:"warn_after_days"`
			DeleteAfterDays int `json:"delete_after_days"`
		} `json:"rule"`
		Counts struct {
			Teams int `json:"teams"`
		} `json:"counts"`
		Teams []struct {
			Name    *string `json:"name"`
			State   string  `json:"state"`
			Members []struct {
				UserID     string `json:"user_id"`
				AccountToo bool   `json:"account_too"`
			} `json:"members"`
		} `json:"teams"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Acting || got.StoppedBy != "inactive-deletion-disabled" {
		t.Errorf("acting %t stopped by %q; with no flags the rule must read as stopped by its own switch", got.Acting, got.StoppedBy)
	}
	if got.Rule.WarnAfterDays != 60 || got.Rule.DeleteAfterDays != 90 || got.Counts.Teams != 1 || len(got.Teams) != 1 {
		t.Fatalf("answer %s", w.Body.String())
	}
	tm := got.Teams[0]
	if tm.Name == nil || *tm.Name != "Northwind Studio" || len(tm.Members) != 1 || !tm.Members[0].AccountToo {
		t.Errorf("team %+v", tm)
	}

	w = getInactivity(inactivityRouter(&inactivitySource{fail: true}), testInternalSecret)
	if w.Code != http.StatusInternalServerError || !strings.Contains(w.Body.String(), "could not be read") || strings.Contains(w.Body.String(), "database down") {
		t.Errorf("failure: %d %s; want a 500 with the route's sentence and not the cause", w.Code, w.Body.String())
	}
}

// TestAdminInactivity_IsWardensAlone: no key, 401; another caller's key (ciphera-id's), 403; Warden's, 200.
func TestAdminInactivity_IsWardensAlone(t *testing.T) {
	r := inactivityRouter(&inactivitySource{})
	for _, c := range []struct {
		name   string
		secret string
		want   int
	}{{"no key", "", http.StatusUnauthorized}, {"a wrong key", "not-a-key", http.StatusUnauthorized},
		{"another caller's key", "the-id-service-secret", http.StatusForbidden}, {"Warden's key", testInternalSecret, http.StatusOK}} {
		if w := getInactivity(r, c.secret); w.Code != c.want {
			t.Errorf("%s: %d, want %d", c.name, w.Code, c.want)
		}
	}
}

// TestAdminInactivity_IsMountedOnlyOnTheInternalAdminSurface reads main.go: one mount, on internalAdmin, GET; a
// comment naming the handler does not count as a mount.
func TestAdminInactivity_IsMountedOnlyOnTheInternalAdminSurface(t *testing.T) {
	src, err := readServerWiring()
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	code := regexp.MustCompile(`(?s)/\*.*?\*/`).ReplaceAllString(string(src), "")
	code = regexp.MustCompile(`(?m)^\s*//.*$`).ReplaceAllString(code, "")
	var mounts []string
	for _, line := range strings.Split(code, "\n") {
		if strings.Contains(line, "AdminInactivityHandler") {
			mounts = append(mounts, strings.TrimSpace(line))
		}
	}
	if len(mounts) != 1 {
		t.Fatalf("AdminInactivityHandler must be mounted exactly once, found %d: %v", len(mounts), mounts)
	}
	if !regexp.MustCompile(`^internalAdmin\.GET\("/inactivity", api\.AdminInactivityHandler\(db, featureFlags\)\)$`).MatchString(mounts[0]) {
		t.Errorf("mounted outside internalAdmin, with the wrong verb or path, or without the kill switches:\n  %s", mounts[0])
	}
}
