package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/permissions"
)

// Integration; self-skips without TEST_DATABASE_URL.
//
// quarantine.manage used to gate six routes. #527 retired all six, which left the permission
// governing exactly one thing: the bot-filtering toggle, and only in the frontend, which disables
// the control for anyone without it. A gate that exists only in the UI is a suggestion — the
// route the toggle saves through (PUT /sites/:id) runs under sites.edit — so the same check now
// lives in the handler, on the field-conditional pattern uptime_enabled already uses.
//
// Three cases, because each pins a different half of the contract:
//   - sites.edit alone, flipping the value  -> 403 naming quarantine.manage, and nothing written
//   - sites.edit alone, echoing the value   -> 200: a tab that PUTs the current value back is
//     not turning bot filtering on or off, and must keep working
//   - sites.edit + quarantine.manage, flip  -> 200 and the row changes
func TestUpdateSite_FilterBotsChangeRequiresQuarantineManage(t *testing.T) {
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)

	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)
	editorOnly := seedRoleWithPermissions(t, db, org, []string{"sites.edit"})
	editorAndFilter := seedRoleWithPermissions(t, db, org, []string{"sites.edit", "quarantine.manage"})
	resolver := permissions.NewResolver(db)

	put := func(roleID, body string) *httptest.ResponseRecorder {
		t.Helper()
		router := gin.New()
		router.Use(setOrg(org), func(c *gin.Context) {
			c.Set("roleID", roleID)
			c.Next()
		})
		router.PUT("/sites/:id", UpdateSiteHandler(db, resolver))
		req := httptest.NewRequest(http.MethodPut, "/sites/"+site.ID, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}
	filterBots := func() bool {
		t.Helper()
		var v bool
		if err := db.DB().QueryRow(`SELECT filter_bots FROM sites WHERE id = $1`, site.ID).Scan(&v); err != nil {
			t.Fatalf("read filter_bots: %v", err)
		}
		return v
	}

	base := filterBots()
	flip := fmt.Sprintf(`{"name":"Test Site","filter_bots":%t}`, !base)
	echo := fmt.Sprintf(`{"name":"Test Site","filter_bots":%t}`, base)

	if w := put(editorOnly, flip); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), string(permissions.QuarantineManage)) {
		t.Fatalf("sites.edit alone flipping filter_bots must 403 naming quarantine.manage, got %d (%s)", w.Code, w.Body.String())
	}
	if got := filterBots(); got != base {
		t.Fatalf("a refused flip must write nothing: filter_bots went %t -> %t", base, got)
	}

	if w := put(editorOnly, echo); w.Code != http.StatusOK {
		t.Fatalf("sites.edit alone echoing the current filter_bots must succeed, got %d (%s)", w.Code, w.Body.String())
	}

	if w := put(editorAndFilter, flip); w.Code != http.StatusOK {
		t.Fatalf("sites.edit + quarantine.manage flipping filter_bots must succeed, got %d (%s)", w.Code, w.Body.String())
	}
	if got := filterBots(); got != !base {
		t.Fatalf("the permitted flip must land: filter_bots is %t, want %t", got, !base)
	}
}
