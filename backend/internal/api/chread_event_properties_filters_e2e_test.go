package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// The page's filters reach the ClickHouse arm of the two event-property routes (15-11-2026).
//
// TestEventPropertyReadsFollowThePageFilters proves the rule through the handlers on the Postgres
// leaf, and the equivalence suites prove the ClickHouse statements against that leaf. Neither sees
// the one line between them: the handler handing its parsed filters to the ARM. Production answers
// from the arm alone, so a handler that filtered its leaf and built its arm over nothing would
// pass both and change nothing for anybody.
//
// The fixture is ClickHouse-ONLY (Postgres never sees these events), so every row in an answer
// is proof the arm answered: three signups, two on a phone carrying plan=pro and one on a desktop
// carrying plan=free. With "device is mobile" the arm must answer pro=2 and nothing else.
//
// MUTATION CHECK (run on 15-11-2026, then restored): with chEventPropertyKeysArm and
// chEventPropertyValuesArm built over `nil` in the two handlers, both "filtered" cases fail
// (keys plan=3, values pro=2 and free=1) while the "no filter" cases still pass.
func TestEventPropertyRoutesApplyThePageFiltersOnClickHouse(t *testing.T) {
	statsE2EResetRouter(t)
	db, orgID, siteID, cc, _ := statsE2ESetup(t, 0)
	chAddr, writerUser, writerPass, _, _ := e2eCHEnv(t)
	ch := e2eCHRawConn(t, chAddr, writerUser, writerPass)
	ctx := context.Background()

	e2eInsertCHOnlyPropertyEvent(t, ctx, ch, siteID, "signup", "mobile", `{"plan": "pro"}`)
	e2eInsertCHOnlyPropertyEvent(t, ctx, ch, siteID, "signup", "mobile", `{"plan": "pro"}`)
	e2eInsertCHOnlyPropertyEvent(t, ctx, ch, siteID, "signup", "desktop", `{"plan": "free"}`)

	SetDashboardEngineConfig(DashboardEngineConfig{Mode: "clickhouse", Client: cc, CHTimeout: 5 * time.Second, WatermarkBudget: time.Second})
	router := chread.NewClient(chread.Config{Client: cc, Surfaces: map[string]config.CHReadMode{CHEventPropertiesSurface: config.CHReadOn}})
	database.SetCHReadModeResolver(router)
	SetCHReadRouterClient(router)

	r := gin.New()
	r.Use(setOrg(orgID))
	r.GET("/sites/:id/goals/:eventName/properties", GetEventPropertyKeysHandler(db))
	r.GET("/sites/:id/goals/:eventName/properties/:propName", GetEventPropertyValuesHandler(db))
	get := func(path, filters string, into any) {
		t.Helper()
		target := "/sites/" + siteID + path + "?period=today"
		if filters != "" {
			target += "&filters=" + url.QueryEscape(filters)
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, target, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s [%s]: status %d, body %s", path, filters, w.Code, w.Body.String())
		}
		if err := json.Unmarshal(w.Body.Bytes(), into); err != nil {
			t.Fatalf("GET %s [%s]: %v (body %s)", path, filters, err, w.Body.String())
		}
	}
	keys := func(filters string) map[string]int {
		var resp struct {
			Keys []*database.EventPropertyKey `json:"keys"`
		}
		get("/goals/signup/properties", filters, &resp)
		out := map[string]int{}
		for _, k := range resp.Keys {
			out[k.Key] = k.Count
		}
		return out
	}
	values := func(filters string) map[string]int {
		var resp struct {
			Values []*database.EventPropertyValue `json:"values"`
		}
		get("/goals/signup/properties/plan", filters, &resp)
		out := map[string]int{}
		for _, v := range resp.Values {
			out[v.Value] = v.Count
		}
		return out
	}
	served := func() float64 {
		return testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(CHEventPropertiesSurface, "clickhouse", "ok"))
	}

	// No filter: all three, from ClickHouse (Postgres holds none of them). The control the
	// filtered cases are read against.
	before := served()
	if got := keys(""); len(got) != 1 || got["plan"] != 3 {
		t.Fatalf("no filter: keys %v, want plan=3 from ClickHouse", got)
	}
	if got := values(""); len(got) != 2 || got["pro"] != 2 || got["free"] != 1 {
		t.Fatalf("no filter: values %v, want pro=2 free=1 from ClickHouse", got)
	}

	// The page's filter, through the handler, into the arm.
	const mobile = "v2:device|is|mobile"
	if got := keys(mobile); len(got) != 1 || got["plan"] != 2 {
		t.Errorf("device is mobile: keys %v, want plan=2", got)
	}
	if got := values(mobile); len(got) != 1 || got["pro"] != 2 {
		t.Errorf("device is mobile: values %v, want pro=2 and nothing else", got)
	}

	// An event_name filter of the page names another event: this read is still signup's.
	if got := values("v2:event_name|is|purchase,device|is|mobile"); len(got) != 1 || got["pro"] != 2 {
		t.Errorf("an event_name filter beside it: values %v, want pro=2 (the path names the event)", got)
	}

	if after := served(); after < before+5 {
		t.Errorf("pulse_analytics_read_total{surface=event_properties,engine=clickhouse,result=ok} rose by %v, want 5 (one per request above)", after-before)
	}
}

// e2eInsertCHOnlyPropertyEvent writes one custom event to ClickHouse only, with the device it
// fired from and its properties as the mirrored jsonb text (a space after each colon, as Postgres
// renders it): a row only ClickHouse can answer with.
func e2eInsertCHOnlyPropertyEvent(t *testing.T, ctx context.Context, ch *sql.DB, siteID, eventName, device, propsJSON string) {
	t.Helper()
	session := "pulse-epf-" + uuid.New().String()
	if _, err := ch.ExecContext(ctx, `
		INSERT INTO pulse.events (id, site_id, session_id, visitor_id, event_name, path, device_type, timestamp, excluded, properties, _version, _deleted)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		uuid.New().String(), siteID, session, session, eventName, "/pricing", device, time.Now().UTC(), false, propsJSON, uint64(1), uint8(0),
	); err != nil {
		t.Fatalf("e2eInsertCHOnlyPropertyEvent: %v", err)
	}
}
