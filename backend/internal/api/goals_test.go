package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// A non-UUID goalId is rejected before any database access.
func TestUpdateGoalHandler_InvalidGoalID_Returns400(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(setOrg(uuid.New().String()))
	router.PATCH("/sites/:id/goals/:goalId", UpdateGoalHandler(database.NewTestClient()))

	body := `{"name":"G","event_name":"signup"}`
	req := httptest.NewRequest(http.MethodPatch,
		"/sites/"+uuid.New().String()+"/goals/not-a-uuid", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("expected 400 for non-UUID goalId, got %d", w.Code)
	}
}

// Integration: a stale/foreign goalId must map to 404, not 500. Self-skips
// without TEST_DATABASE_URL; expects a fully-migrated DSN (goals table).
func TestUpdateGoalHandler_NotFound_Returns404(t *testing.T) {
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)

	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)

	router := gin.New()
	router.Use(setOrg(org))
	router.PATCH("/sites/:id/goals/:goalId", UpdateGoalHandler(db))

	body := `{"name":"G","event_name":"signup"}`
	req := httptest.NewRequest(http.MethodPatch,
		"/sites/"+site.ID+"/goals/"+uuid.New().String(), strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Errorf("expected 404 for unknown goal, got %d", w.Code)
	}
}

// Integration: the DB layer surfaces the "goal not found" sentinel (instead of a
// wrapped sql.ErrNoRows) so the handler can map it to 404.
func TestUpdateGoal_QueryLayer_NotFound(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := t.Context()

	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)

	_, err := db.UpdateGoal(ctx, uuid.New().String(), site.ID, "G", "signup")
	if err == nil || err.Error() != "goal not found" {
		t.Fatalf("expected 'goal not found' sentinel, got %v", err)
	}
}
