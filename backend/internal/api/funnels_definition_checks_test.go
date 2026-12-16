package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// What create, update and the preview accept, through the handlers:
//
//   - a regex step is checked as the reads run it (RE2, ClickHouse's match()): a back-reference, which the Postgres
//     check let through and every read of the funnel then failed on, is refused with a 400 naming the step;
//   - property filters on a page step are refused (the engine never reads them there);
//   - spaces around a step's value and a property filter's key and value are trimmed before the checks and the save,
//     so a pasted " / " is stored as "/" and an exact step matches;
//   - a step's order is its place in the list: the dashboard's editor sends none, and until 16-12-2026 create and
//     update refused such a save 400 ("steps must have sequential order") while the preview, which numbered the steps,
//     passed.
//
// A live database is required: the handlers check the site first.
func TestFunnelDefinitionChecksAtCreateUpdateAndPreview(t *testing.T) {
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)
	orgID := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, orgID)

	router := gin.New()
	router.Use(setOrg(orgID))
	router.POST("/sites/:id/funnels", CreateFunnelHandler(db))
	router.PUT("/sites/:id/funnels/:funnelID", UpdateFunnelHandler(db))
	router.POST("/sites/:id/funnels/preview", PreviewFunnelHandler(db))
	send := func(method, path string, body any) *httptest.ResponseRecorder {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		req := httptest.NewRequest(method, "/sites/"+site.ID+path, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		router.ServeHTTP(w, req)
		return w
	}
	type step = map[string]any
	home := step{"order": 0, "name": "Home", "value": "/", "type": "exact"}
	backReference := step{"order": 1, "name": "Blog", "value": `^/(blog|news)/\1$`, "type": "regex"}
	pageWithFilters := step{"order": 1, "name": "Pricing", "value": "/pricing", "type": "exact",
		"property_filters": []step{{"key": "plan", "operator": "is", "value": "pro"}}}

	refused := func(label string, w *httptest.ResponseRecorder, want string) {
		t.Helper()
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), want) {
			t.Errorf("%s: %d %s, want 400 saying %q", label, w.Code, w.Body.String(), want)
		}
	}
	refused("create with a back-reference", send(http.MethodPost, "/funnels", map[string]any{"name": "Blog", "steps": []step{home, backReference}}),
		"steps[1].value is not a valid regular expression")
	refused("preview with a back-reference", send(http.MethodPost, "/funnels/preview?start_date=2026-11-01&end_date=2026-11-02", map[string]any{"steps": []step{home, backReference}}),
		"steps[1].value is not a valid regular expression")
	refused("create with property filters on a page step", send(http.MethodPost, "/funnels", map[string]any{"name": "Pricing", "steps": []step{home, pageWithFilters}}),
		"steps[1]: property filters only apply to event steps")

	w := send(http.MethodPost, "/funnels", map[string]any{"name": "Padded", "steps": []step{
		{"order": 0, "name": "Home", "value": " / ", "type": "exact"},
		{"order": 1, "name": "Signup", "value": " signup\t", "category": "event",
			"property_filters": []step{{"key": " plan ", "operator": "is", "value": " pro "}}},
	}})
	if w.Code != http.StatusCreated {
		t.Fatalf("create with padded values: %d %s, want 201", w.Code, w.Body.String())
	}
	var created database.Funnel
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	stored, err := db.GetFunnelByID(context.Background(), created.ID, site.ID)
	if err != nil {
		t.Fatal(err)
	}
	if s := stored.Steps; s[0].Value != "/" || s[1].Value != "signup" || s[1].PropertyFilters[0].Key != "plan" || s[1].PropertyFilters[0].Value != "pro" {
		t.Errorf("stored steps %+v, want the values, the filter's key and its value trimmed", s)
	}

	refused("update with a back-reference", send(http.MethodPut, "/funnels/"+created.ID, map[string]any{"name": "Padded", "steps": []step{home, backReference}}),
		"steps[1].value is not a valid regular expression")
	refused("update to an all-space value", send(http.MethodPut, "/funnels/"+created.ID, map[string]any{"name": "Padded", "steps": []step{
		home, {"order": 1, "name": "Blank", "value": "   ", "type": "contains"}}}), "steps[1].value is required")

	// Steps without an order, as the dashboard's editor sends them: create and update take the order from the list.
	unnumbered := []step{{"name": "Home", "value": "/", "type": "exact"}, {"name": "Signup", "value": "signup", "category": "event"}}
	w = send(http.MethodPost, "/funnels", map[string]any{"name": "Unnumbered", "steps": unnumbered})
	if w.Code != http.StatusCreated {
		t.Fatalf("create with steps that carry no order: %d %s, want 201", w.Code, w.Body.String())
	}
	var made database.Funnel
	if err := json.Unmarshal(w.Body.Bytes(), &made); err != nil {
		t.Fatal(err)
	}
	if stored, err := db.GetFunnelByID(context.Background(), made.ID, site.ID); err != nil {
		t.Fatal(err)
	} else if s := stored.Steps; len(s) != 2 || s[0].Order != 0 || s[1].Order != 1 || s[0].Value != "/" {
		t.Errorf("stored steps %+v, want / at 0 and signup at 1", s)
	}
	w = send(http.MethodPut, "/funnels/"+made.ID, map[string]any{"name": "Unnumbered", "steps": []step{unnumbered[1], unnumbered[0]}})
	if w.Code != http.StatusOK {
		t.Fatalf("update with steps that carry no order: %d %s, want 200", w.Code, w.Body.String())
	}
	if stored, err := db.GetFunnelByID(context.Background(), made.ID, site.ID); err != nil {
		t.Fatal(err)
	} else if s := stored.Steps; len(s) != 2 || s[0].Order != 0 || s[1].Order != 1 || s[0].Value != "signup" {
		t.Errorf("stored steps after the swap %+v, want signup at 0 and / at 1", s)
	}
}
