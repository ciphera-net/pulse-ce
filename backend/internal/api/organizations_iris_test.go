//go:build !community

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/identity"
	"github.com/ciphera/pulse-backend/internal/iris"
)

// PUL-41 (options round 2, A): a rename reaches Iris's workspace-name mirror on
// the rename's own push, not only on the 15-minute sweep, so the next email's
// workspace line carries the new name. A slug-only change pushes nothing.
func TestRenameOrganizationHandler_PushesTheNewNameToIris(t *testing.T) {
	db := dbtesting.OpenDB(t)
	ctx := context.Background()
	owner := uuid.New().String()
	org, err := db.CreateOrganizationWithOwner(ctx, "Before", "before-"+uuid.New().String()[:8], owner)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	cleanupOrgRoute(t, db, org.ID)

	idSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK) // every member exists
	}))
	defer idSrv.Close()
	var mu sync.Mutex
	var names []any
	irisSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		names = append(names, body["name"])
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"added":0,"removed":0,"kept":1,"skipped_disabled":0}`))
	}))
	defer irisSrv.Close()
	ms := &iris.MemberSync{Source: db, Iris: iris.New(irisSrv.URL, "s"), Identity: identity.New(idSrv.URL, "s")}

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.PUT("/api/v1/organizations/:id", func(c *gin.Context) { c.Set("userID", owner); c.Next() },
		RenameOrganizationHandler(db, orgRoutesCfg(), ms))
	pushed := func() []any {
		mu.Lock()
		defer mu.Unlock()
		return append([]any(nil), names...)
	}

	w := orgRoutesDo(t, r, http.MethodPut, "/api/v1/organizations/"+org.ID, map[string]string{"name": "After", "slug": org.Slug})
	if w.Code != http.StatusOK {
		t.Fatalf("rename status = %d (%s)", w.Code, w.Body.String())
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(pushed()) == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if got := pushed(); len(got) != 1 || got[0] != "After" {
		t.Fatalf("pushes to Iris after a rename = %v, want exactly one carrying name \"After\"", got)
	}

	// The same name with a new slug: nothing for Iris to learn.
	w = orgRoutesDo(t, r, http.MethodPut, "/api/v1/organizations/"+org.ID,
		map[string]string{"name": "After", "slug": "moved-" + uuid.New().String()[:8]})
	if w.Code != http.StatusOK {
		t.Fatalf("slug change status = %d (%s)", w.Code, w.Body.String())
	}
	time.Sleep(300 * time.Millisecond)
	if got := pushed(); len(got) != 1 {
		t.Errorf("a slug-only change pushed to Iris: %v", got)
	}
}
