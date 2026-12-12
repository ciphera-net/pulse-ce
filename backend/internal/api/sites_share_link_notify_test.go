package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/permissions"
)

// TestUpdateSite_ShareLinkSwitchedOnTellsTheOwnerAndAdmins: the site update's hook (copy round 9, N6) against the real
// schema. Iris is not configured in tests, so a produce spools: the request lands in iris_outbox, read back here.
// Selected in CI by copy-round-9.txt.
//
// MUST FAIL ON: an email on a save that leaves sharing on, or that turns it off; the team fan-out; a member told.
func TestUpdateSite_ShareLinkSwitchedOnTellsTheOwnerAndAdmins(t *testing.T) {
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)

	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)
	owner := dbtesting.SeedOrgMember(t, db, org, "owner")
	admin := dbtesting.SeedOrgMember(t, db, org, "admin")
	dbtesting.SeedOrgMember(t, db, org, "member")
	editor := seedRoleWithPermissions(t, db, org, []string{"sites.edit"})
	t.Cleanup(func() {
		_, _ = db.DB().Exec(`DELETE FROM iris_outbox WHERE dedup_key LIKE $1`, "site_share_link_enabled:"+site.ID+":%")
	})

	router := gin.New()
	router.Use(setOrg(org), func(c *gin.Context) {
		c.Set("roleID", editor)
		c.Next()
	})
	router.PUT("/sites/:id", UpdateSiteHandler(db, permissions.NewResolver(db)))
	put := func(t *testing.T, body string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPut, "/sites/"+site.ID, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("PUT %s: %d %s", body, w.Code, w.Body.String())
		}
	}
	type produced struct {
		TypeKey    string `json:"type_key"`
		FanOutOrg  bool   `json:"fan_out_org"`
		Recipients []struct {
			SubjectRef string `json:"subject_ref"`
		} `json:"recipients"`
		Payload map[string]string `json:"payload"`
	}
	spooled := func(t *testing.T) []produced {
		t.Helper()
		rows, err := db.DB().QueryContext(context.Background(),
			`SELECT request FROM iris_outbox WHERE dedup_key LIKE $1 ORDER BY dedup_key`, "site_share_link_enabled:"+site.ID+":%")
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []produced
		for rows.Next() {
			var raw []byte
			if err := rows.Scan(&raw); err != nil {
				t.Fatal(err)
			}
			var p produced
			if err := json.Unmarshal(raw, &p); err != nil {
				t.Fatal(err)
			}
			out = append(out, p)
		}
		return out
	}

	put(t, `{"name":"Test Site","is_public":false}`)
	if got := spooled(t); len(got) != 0 {
		t.Fatalf("a save keeping sharing off produced %+v", got)
	}
	put(t, `{"name":"Test Site","is_public":true}`)
	got := spooled(t)
	if len(got) != 1 {
		t.Fatalf("switching sharing on produced %d events, want 1", len(got))
	}
	var to []string
	for _, r := range got[0].Recipients {
		to = append(to, r.SubjectRef)
	}
	sort.Strings(to)
	want := []string{owner, admin}
	sort.Strings(want)
	if got[0].TypeKey != "site_share_link_enabled" || got[0].FanOutOrg || strings.Join(to, ",") != strings.Join(want, ",") {
		t.Errorf("produced %+v, want site_share_link_enabled to the owner and the admin by name, no fan-out", got[0])
	}
	stored, err := db.GetSiteByID(context.Background(), site.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got[0].Payload["site_id"] != site.ID || got[0].Payload["domain"] != stored.Domain || got[0].Payload["enabled_on"] == "" {
		t.Errorf("payload %v, want the site, its domain and the day", got[0].Payload)
	}

	put(t, `{"name":"Test Site","is_public":true}`) // already on
	put(t, `{"name":"Test Site","timezone":"UTC"}`) // another tab, sharing omitted (kept on)
	put(t, `{"name":"Test Site","is_public":false}`)
	if n := len(spooled(t)); n != 1 {
		t.Errorf("saves that kept sharing on or turned it off produced %d more events, want none", n-1)
	}
	put(t, `{"name":"Test Site","is_public":true}`)
	if n := len(spooled(t)); n != 2 {
		t.Errorf("switched on a second time: %d events in all, want 2 (one per switch)", n)
	}
}
