package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
)

// TestVisitorsPageReadsThroughTheHandlers: the Visitors page's additions through the real handlers and routes, on
// visitors only ClickHouse holds: the Converted tab with each row's day and own events, the strip with Converted and
// the period before, the strip under a filter, a visit's campaign, and the 400s. The wire is what the page reads.
// The reads' answers are proven in internal/database (TestVisitorScopedReadsOnClickHouse); this proves the wiring.
func TestVisitorsPageReadsThroughTheHandlers(t *testing.T) {
	statsE2EResetRouter(t)
	db, orgID, siteID, cc, _ := statsE2ESetup(t, 0)
	chAddr, writerUser, writerPass, _, _ := e2eCHEnv(t)
	ch := e2eCHRawConn(t, chAddr, writerUser, writerPass)
	ctx := context.Background()
	if _, err := db.DB().ExecContext(ctx, `UPDATE sites SET visitor_views_enabled = true, timezone = 'UTC',
		collect_page_paths = true, collect_referrers = true WHERE id = $1`, siteID); err != nil {
		t.Fatalf("enable visitor views: %v", err)
	}
	if _, err := db.CreateGoal(ctx, siteID, "Signups", "signup"); err != nil {
		t.Fatalf("name signup: %v", err)
	}

	sA, sB := strings.Repeat("a", 32), strings.Repeat("b", 32)
	now := time.Now().UTC()
	insert := func(session, name, path, country, utmSource string, at time.Time) {
		t.Helper()
		var utm any
		if utmSource != "" {
			utm = utmSource
		}
		if _, err := ch.ExecContext(ctx, `INSERT INTO pulse.events (`+e2eChEventCols+`, _version, _deleted) VALUES (
			?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			uuid.New().String(), siteID, session, nil, name,
			path, nil,
			country, nil, nil, "desktop", nil,
			nil, nil, nil, nil,
			utm, nil, nil, nil, nil,
			at, nil, nil, nil, nil,
			false, nil, uint64(1), uint8(0),
		); err != nil {
			t.Fatalf("insert %s %s: %v", session, name, err)
		}
	}
	insert(sA, "pageview", "/", "BE", "newsletter", now.Add(-3*time.Minute))
	insert(sA, "signup", "/", "BE", "", now.Add(-2*time.Minute))
	insert(sB, "pageview", "/pricing", "NL", "", now.Add(-time.Minute))

	// The roster's own reads (the visits list among them) route to ClickHouse as in production: the engine on and
	// CH_READ_VISITORS on. The page's new reads call their arms directly.
	SetDashboardEngineConfig(DashboardEngineConfig{Mode: "clickhouse", Client: cc, CHTimeout: 5 * time.Second, WatermarkBudget: time.Second})
	router := chread.NewClient(chread.Config{Client: cc, Surfaces: map[string]config.CHReadMode{database.CHVisitorsSurface: config.CHReadOn}})
	database.SetCHReadModeResolver(router)
	SetCHReadRouterClient(router)
	database.SetVisitorStateArms(cc.VisitorStateArms(30*time.Second, 2*time.Second))
	database.SetVisitorScopedArms(cc.VisitorScopedArms(30*time.Second, 2*time.Second, 10_000_000))
	t.Cleanup(func() { database.SetVisitorStateArms(nil); database.SetVisitorScopedArms(nil) })

	r := gin.New()
	r.Use(setOrg(orgID))
	r.GET("/sites/:id/visitors", GetVisitorsHandler(db, nil))
	r.GET("/sites/:id/visitors/summary", GetVisitorsSummaryHandler(db))
	r.GET("/sites/:id/visitors/:key", GetVisitorProfileHandler(db, nil))
	r.GET("/sites/:id/visitors/:key/visits", GetVisitorVisitsHandler(db))
	get := func(target string, into any) int {
		t.Helper()
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/sites/"+siteID+target, nil))
		if into != nil && w.Code == http.StatusOK {
			if err := json.Unmarshal(w.Body.Bytes(), into); err != nil {
				t.Fatalf("GET %s: decode: %v (%s)", target, err, w.Body.String())
			}
		}
		if w.Code != http.StatusOK {
			t.Logf("GET %s: %d %s", target, w.Code, w.Body.String())
		}
		return w.Code
	}

	// The Converted tab, with each row's day: sA only (it fired the named signup), its one own event, its day of two
	// steps.
	var list struct {
		Visitors []struct {
			Key       string `json:"visitor_key"`
			OwnEvents *int   `json:"own_events"`
			Day       []struct {
				Steps []struct {
					EventName string  `json:"event_name"`
					Path      *string `json:"path"`
				} `json:"steps"`
			} `json:"day"`
		} `json:"visitors"`
		Total int `json:"total"`
	}
	if code := get("/visitors?period=today&only=converted&include=day", &list); code != http.StatusOK {
		t.Fatalf("the Converted tab: status %d", code)
	}
	if list.Total != 1 || len(list.Visitors) != 1 || list.Visitors[0].Key != sA {
		t.Fatalf("the Converted tab = %+v, want sA alone", list)
	}
	v := list.Visitors[0]
	if v.OwnEvents == nil || *v.OwnEvents != 1 || len(v.Day) != 1 || len(v.Day[0].Steps) != 2 ||
		v.Day[0].Steps[0].EventName != "pageview" || v.Day[0].Steps[0].Path == nil || *v.Day[0].Steps[0].Path != "/" ||
		v.Day[0].Steps[1].EventName != "signup" {
		t.Errorf("sA's row = %+v, want 1 own event and a day of the pageview of / then signup", v)
	}

	// The strip: every visitor today (sA, sB and the setup's own pageview), Converted counting the named signup, and
	// yesterday as the period before; under a filter, only sA.
	var strip struct {
		Current struct {
			Visitors  int  `json:"visitors"`
			Converted *int `json:"converted"`
		} `json:"current"`
		Previous *struct {
			Visitors int `json:"visitors"`
		} `json:"previous"`
		NamedEvents int `json:"named_events"`
	}
	if code := get("/visitors/summary?period=today", &strip); code != http.StatusOK {
		t.Fatalf("the strip: status %d", code)
	}
	if strip.Current.Visitors != 3 || strip.Current.Converted == nil || *strip.Current.Converted != 1 || strip.NamedEvents != 1 ||
		strip.Previous == nil || strip.Previous.Visitors != 0 {
		t.Errorf("the strip = %+v, want 3 visitors, 1 converted, 1 named event and an empty yesterday", strip)
	}
	if code := get("/visitors/summary?period=today&filters="+url.QueryEscape("v2:country|is|BE"), &strip); code != http.StatusOK ||
		strip.Current.Visitors != 1 || strip.Current.Converted == nil || *strip.Current.Converted != 1 {
		t.Errorf("the strip, country is BE: status %d, %+v, want 1 visitor, 1 converted", code, strip)
	}

	// A visit's campaign, keyed as the visits list keys it.
	var visits struct {
		Visits []struct {
			Campaign *struct {
				Source *string `json:"utm_source"`
			} `json:"campaign"`
		} `json:"visits"`
	}
	if code := get("/visitors/"+sA+"/visits?period=today&include=campaign", &visits); code != http.StatusOK ||
		len(visits.Visits) != 1 || visits.Visits[0].Campaign == nil || visits.Visits[0].Campaign.Source == nil ||
		*visits.Visits[0].Campaign.Source != "newsletter" {
		t.Errorf("sA's visits with their campaign: status %d, %+v, want one visit from newsletter", code, visits)
	}

	// Refusals.
	for _, target := range []string{"/visitors?period=today&only=bogus", "/visitors?period=today&include=campaign",
		"/visitors?period=today&sort=bogus", "/visitors/" + sA + "/visits?period=today&include=day"} {
		if code := get(target, nil); code != http.StatusBadRequest {
			t.Errorf("GET %s: status %d, want 400", target, code)
		}
	}
}
