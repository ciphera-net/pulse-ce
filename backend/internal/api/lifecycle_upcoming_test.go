//go:build !community

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/jobs"
)

// The operator's upcoming-lifecycle-emails route. No database: the schedule is jobs.LifecycleUpcoming's, tested in
// internal/jobs; this pins the route's parameters, its answers, its auth and its mount.

type upcomingSource struct {
	gotDays int
	gotOrg  string
	calls   int
	res     *jobs.LifecycleUpcomingResult
	err     error
}

func (s *upcomingSource) Upcoming(_ context.Context, days int, org string) (*jobs.LifecycleUpcomingResult, error) {
	s.calls++
	s.gotDays, s.gotOrg = days, org
	return s.res, s.err
}

func upcomingTestResult() *jobs.LifecycleUpcomingResult {
	name := "Northwind Studio"
	return &jobs.LifecycleUpcomingResult{
		GeneratedAt: time.Date(2026, 11, 9, 22, 0, 0, 0, time.UTC),
		WindowDays:  7,
		Rows: []jobs.UpcomingEmail{
			{OrganizationID: "11111111-1111-4111-8111-111111111111", OrganizationName: &name, EmailType: "lifecycle_no_site",
				Source: jobs.UpcomingSourceJourney, Journey: "Lifecycle: no site", DueAt: time.Date(2026, 11, 11, 22, 0, 0, 0, time.UTC),
				Basis: "owner joined + 3 days", Precision: jobs.UpcomingPrecisionExact, BlockedBy: []string{"kill_switch:customer-email-disabled"}},
			{OrganizationID: "22222222-2222-4222-8222-222222222222", EmailType: "summary_weekly",
				Source: jobs.UpcomingSourceWeeklySummary, DueAt: time.Date(2026, 11, 16, 7, 0, 0, 0, time.UTC),
				Basis: "weekly slot Monday 08:00 Europe/Brussels, week of 9 Nov", Precision: jobs.UpcomingPrecisionWithin17m, BlockedBy: []string{}},
		},
	}
}

func upcomingRouter(src LifecycleUpcomingSource) *gin.Engine {
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{InternalSecretWarden: testInternalSecret, InternalSecretID: "the-id-service-secret"}
	r := gin.New()
	g := r.Group("/internal")
	g.Use(InternalAuthMiddleware(cfg))
	// * As main.go wires it: Warden's key opens the group, another caller's key is a 403.
	ga := g.Group("/admin", RequireInternalCaller("admin", InternalCallerWarden))
	ga.GET("/lifecycle/upcoming", AdminLifecycleUpcomingHandler(src))
	return r
}

func getUpcoming(r *gin.Engine, query, secret string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/internal/admin/lifecycle/upcoming"+query, nil)
	if secret != "" {
		req.Header.Set("X-Internal-Secret", secret)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestAdminLifecycleUpcoming_ParametersAndAnswer(t *testing.T) {
	src := &upcomingSource{res: upcomingTestResult()}
	r := upcomingRouter(src)

	// No parameters: a week, every workspace.
	w := getUpcoming(r, "", testInternalSecret)
	if w.Code != http.StatusOK || src.gotDays != jobs.UpcomingDefaultDays || src.gotOrg != "" {
		t.Fatalf("defaults: %d, days %d, org %q", w.Code, src.gotDays, src.gotOrg)
	}
	if jobs.UpcomingDefaultDays != 7 || jobs.UpcomingMaxDays != 31 {
		t.Errorf("the contract is a default of 7 days and a maximum of 31, got %d and %d", jobs.UpcomingDefaultDays, jobs.UpcomingMaxDays)
	}

	// The documented keys, and the nullable ones present.
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	keys := func(m map[string]any) []string {
		var out []string
		for k := range m {
			out = append(out, k)
		}
		sort.Strings(out)
		return out
	}
	if got := keys(body); !reflect.DeepEqual(got, []string{"feed_last_success_at", "generated_at", "rows", "window_days"}) {
		t.Errorf("top-level keys %v", got)
	}
	if body["feed_last_success_at"] != nil || body["generated_at"] != "2026-11-09T22:00:00Z" {
		t.Errorf("feed_last_success_at must be present and null here, generated_at an RFC 3339 instant: %v %v", body["feed_last_success_at"], body["generated_at"])
	}
	rows := body["rows"].([]any)
	if len(rows) != 2 {
		t.Fatalf("rows: %v", rows)
	}
	journey, weekly := rows[0].(map[string]any), rows[1].(map[string]any)
	if got := keys(journey); !reflect.DeepEqual(got, []string{"basis", "blocked_by", "due_at", "email_type", "journey", "organization_id", "organization_name", "precision", "source", "timezone"}) {
		t.Errorf("journey row keys %v", got)
	}
	if got := keys(weekly); !reflect.DeepEqual(got, []string{"basis", "blocked_by", "due_at", "email_type", "organization_id", "organization_name", "precision", "source", "timezone"}) {
		t.Errorf("weekly row keys %v (no journey key outside a journey)", got)
	}
	if weekly["organization_name"] != nil {
		t.Errorf("an unknown name is null: %v", weekly["organization_name"])
	}
	if blocked, ok := weekly["blocked_by"].([]any); !ok || len(blocked) != 0 {
		t.Errorf("blocked_by is an empty list, never null: %#v", weekly["blocked_by"])
	}
	if journey["due_at"] != "2026-11-11T22:00:00Z" || journey["precision"] != "exact" || journey["source"] != "journey" {
		t.Errorf("journey row: %v", journey)
	}

	// Explicit parameters, the workspace id in its canonical lowercase form whatever the caller sent.
	w = getUpcoming(r, "?days=31&org=11111111-1111-4111-8111-11111111ABCD", testInternalSecret)
	if w.Code != http.StatusOK || src.gotDays != 31 || src.gotOrg != "11111111-1111-4111-8111-11111111abcd" {
		t.Errorf("explicit: %d, days %d, org %q", w.Code, src.gotDays, src.gotOrg)
	}
	w = getUpcoming(r, "?days=1&org=", testInternalSecret)
	if w.Code != http.StatusOK || src.gotDays != 1 || src.gotOrg != "" {
		t.Errorf("an empty org is no filter: %d, days %d, org %q", w.Code, src.gotDays, src.gotOrg)
	}
}

func TestAdminLifecycleUpcoming_RefusesBadInputBeforeReadingAnything(t *testing.T) {
	src := &upcomingSource{res: upcomingTestResult()}
	r := upcomingRouter(src)
	for _, q := range []string{"?days=0", "?days=32", "?days=-3", "?days=abc", "?days=7.5", "?days=", "?org=ciphera", "?org=1234", "?days=7&org=not-a-uuid"} {
		if w := getUpcoming(r, q, testInternalSecret); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", q, w.Code)
		}
	}
	if src.calls != 0 {
		t.Errorf("a refused request must not read anything: %d reads", src.calls)
	}
}

func TestAdminLifecycleUpcoming_Failures(t *testing.T) {
	// A read that failed is a 500 with no detail: the error names tables and queries.
	src := &upcomingSource{err: errors.New(`read workspaces: pq: relation "organizations" does not exist`)}
	w := getUpcoming(upcomingRouter(src), "", testInternalSecret)
	if w.Code != http.StatusInternalServerError || strings.Contains(w.Body.String(), "organizations") || strings.Contains(w.Body.String(), "pq") {
		t.Errorf("a failed read: %d %s", w.Code, w.Body.String())
	}
	// The schedule's own window refusal is the caller's mistake.
	src = &upcomingSource{err: jobs.ErrUpcomingWindow}
	if w := getUpcoming(upcomingRouter(src), "", testInternalSecret); w.Code != http.StatusBadRequest {
		t.Errorf("a refused window: %d, want 400", w.Code)
	}
}

// TestAdminLifecycleUpcoming_IsWardensAlone: no key, 401; another caller's key (ciphera-id's), 403; Warden's, 200.
func TestAdminLifecycleUpcoming_IsWardensAlone(t *testing.T) {
	src := &upcomingSource{res: upcomingTestResult()}
	r := upcomingRouter(src)
	for _, c := range []struct {
		name, secret string
		want         int
	}{{"no key", "", http.StatusUnauthorized}, {"a wrong key", "not-a-key", http.StatusUnauthorized},
		{"another caller's key", "the-id-service-secret", http.StatusForbidden}, {"Warden's key", testInternalSecret, http.StatusOK}} {
		if w := getUpcoming(r, "", c.secret); w.Code != c.want {
			t.Errorf("%s: %d, want %d", c.name, w.Code, c.want)
		}
	}
	if src.calls != 1 {
		t.Errorf("only Warden's request reads the schedule: %d reads", src.calls)
	}
}

// 🔴 THE OPERATOR-ONLY BOUNDARY, ENFORCED AS DATA, as the Cerberus console's: the handler is mounted exactly once in
// cmd/server/main.go, on internalAdmin and with its verb and path. Comments are stripped before scanning, so a doc
// comment naming the handler does not count as a mount.
func TestAdminLifecycleUpcoming_IsMountedOnlyOnTheInternalAdminSurface(t *testing.T) {
	src, err := readServerWiring()
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}
	code := regexp.MustCompile(`(?s)/\*.*?\*/`).ReplaceAllString(string(src), "")
	code = regexp.MustCompile(`(?m)^\s*//.*$`).ReplaceAllString(code, "")

	var mounts []string
	for _, line := range strings.Split(code, "\n") {
		if strings.Contains(line, "AdminLifecycleUpcomingHandler") {
			mounts = append(mounts, strings.TrimSpace(line))
		}
	}
	if len(mounts) != 1 {
		t.Fatalf("AdminLifecycleUpcomingHandler must be mounted exactly once, found %d: %v", len(mounts), mounts)
	}
	if !regexp.MustCompile(`^internalAdmin\.GET\("/lifecycle/upcoming",`).MatchString(mounts[0]) {
		t.Errorf("mounted outside internalAdmin or with the wrong verb or path:\n  %s", mounts[0])
	}
}
