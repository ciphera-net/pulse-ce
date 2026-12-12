package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/permissions"
)

// Integration; self-skips without TEST_DATABASE_URL. Same setOrg/UpdateSiteHandler shape as
// sites_privacy_signals_test.go.
//
// Since 14-11-2026 the tracking script takes its settings from the site, so a save of the script's switches takes
// effect on the site at once and a switched-off kind stops arriving from that instant. A change writes exactly one
// site_script_features_changed row naming each switch that changed, flat (`outbound: false, previous_outbound:
// true`), so the audit tab and a watcher expecting the drop can date it; a save that changes nothing writes none.

func TestUpdateSite_ScriptFeatures_AuditRowNamesEachChangedSwitch(t *testing.T) {
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)

	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)
	editor := seedRoleWithPermissions(t, db, org, []string{"sites.edit"})
	resolver := permissions.NewResolver(db)

	router := gin.New()
	router.Use(setOrg(org), func(c *gin.Context) {
		c.Set("roleID", editor)
		c.Next()
	})
	router.PUT("/sites/:id", UpdateSiteHandler(db, resolver))

	save := func(body string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPut, "/sites/"+site.ID, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("save %s: %d %s", body, w.Code, w.Body.String())
		}
	}
	rows := func() []map[string]interface{} {
		t.Helper()
		r, err := db.DB().Query(
			`SELECT payload FROM org_audit_log WHERE org_id = $1 AND action = 'site_script_features_changed' ORDER BY occurred_at`,
			org)
		if err != nil {
			t.Fatalf("read audit rows: %v", err)
		}
		defer r.Close()
		var out []map[string]interface{}
		for r.Next() {
			var raw []byte
			if err := r.Scan(&raw); err != nil {
				t.Fatal(err)
			}
			var m map[string]interface{}
			if err := json.Unmarshal(raw, &m); err != nil {
				t.Fatalf("unmarshal %s: %v", raw, err)
			}
			out = append(out, m)
		}
		return out
	}

	// * The settings page saves every switch at once (featuresPayload): here two of seven differ from the defaults.
	save(`{"name":"Test Site","script_features":{"scroll":true,"outbound":false,"downloads":true,"interactions":true,"clicks":true,"copy":true,"forms":true}}`)
	got := rows()
	if len(got) != 1 {
		t.Fatalf("site_script_features_changed rows = %d, want exactly 1 (one row per save)", len(got))
	}
	want := map[string]interface{}{
		"site_id":  site.ID,
		"outbound": false, "previous_outbound": true,
		"interactions": true, "previous_interactions": false,
	}
	if !reflect.DeepEqual(got[0], want) {
		t.Fatalf("payload = %v, want %v (flat, the changed switches only)", got[0], want)
	}

	// * The same values again, and a save that leaves the switches out: no new row.
	save(`{"name":"Test Site","script_features":{"scroll":true,"outbound":false,"downloads":true,"interactions":true,"clicks":true,"copy":true,"forms":true}}`)
	save(`{"name":"Test Site","timezone":"UTC"}`)
	if n := len(rows()); n != 1 {
		t.Fatalf("site_script_features_changed rows = %d after saves that changed no switch, want still 1", n)
	}

	// * Switching one back writes one more row, naming only that switch.
	save(`{"name":"Test Site","script_features":{"scroll":true,"outbound":true,"downloads":true,"interactions":true,"clicks":true,"copy":true,"forms":true}}`)
	got = rows()
	if len(got) != 2 {
		t.Fatalf("site_script_features_changed rows = %d, want 2", len(got))
	}
	if want := map[string]interface{}{"site_id": site.ID, "outbound": true, "previous_outbound": false}; !reflect.DeepEqual(got[1], want) {
		t.Fatalf("second payload = %v, want %v", got[1], want)
	}
}
