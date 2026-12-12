package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/gin-gonic/gin"
)

// * POST /sites reads the typed address through the one definition every door shares (sitescan.SiteHost) and counts
// * the "www." twin as the same address, against Postgres (an internal note,
// * 3.1 and 3.2). Until 03-12-2026 the handler had validators of its own: a pasted address was refused, a leading
// * "www." was kept, and with www.example.com registered example.com could be registered as a second site.

type createdSite struct {
	ID     string `json:"id"`
	Domain string `json:"domain"`
	Slug   string `json:"slug"`
	Error  string `json:"error"`
	Code   string `json:"code"`
}

// postSite adds a site as a member of orgID and returns the status and the decoded answer. A created site is
// deleted at cleanup.
func postSite(t *testing.T, db *database.Client, orgID, domain string) (int, createdSite) {
	t.Helper()
	return postSiteWith(t, db, orgID, domain, nil)
}

// postSiteWith is postSite with the trigger that asks for the site's picture.
func postSiteWith(t *testing.T, db *database.Client, orgID, domain string, pictures *SitePictureTrigger) (int, createdSite) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(func(c *gin.Context) {
		c.Set("userID", uuid.New().String())
		c.Set("organizationID", orgID)
		c.Next()
	})
	router.POST("/sites", CreateSiteHandler(db, pictures))
	body, _ := json.Marshal(map[string]string{"domain": domain, "name": "Address Test"})
	req := httptest.NewRequest(http.MethodPost, "/sites", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	var out createdSite
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	if w.Code == http.StatusCreated && out.ID != "" {
		t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM sites WHERE id = $1`, out.ID) })
	}
	return w.Code, out
}

func TestCreateSite_ReadsTheAddressByTheOneDefinition(t *testing.T) {
	db := dbtesting.OpenDB(t)
	orgID := dbtesting.SeedOrg(t, db)
	// * A name of its own per run, on a public ending (".example" would be refused as not public).
	host := "addr-" + uuid.New().String()[:12] + ".example.com"

	// * What a person pastes: a scheme, "www.", capitals, a port, a path, a query.
	code, site := postSite(t, db, orgID, "https://WWW."+strings.ToUpper(host[:4])+host[4:]+":443/shop?utm=1")
	if code != http.StatusCreated {
		t.Fatalf("a pasted address: code %d (%+v), want 201", code, site)
	}
	if site.Domain != host || site.Slug != strings.ReplaceAll(host, ".", "-") {
		t.Errorf("registered as %q with slug %q, want %q and its slug", site.Domain, site.Slug, host)
	}
	var stored string
	if err := db.DB().QueryRow(`SELECT domain FROM sites WHERE id = $1`, site.ID).Scan(&stored); err != nil || stored != host {
		t.Errorf("the row holds %q (%v), want %q", stored, err, host)
	}

	refused := []struct {
		typed, wantCode, wantError string
	}{
		{"nodot", "DOMAIN_INVALID", "That does not look like a valid domain. Enter the site you want to track, like example.com."},
		{"exa mple.com", "DOMAIN_INVALID", ""},
		{`x" src="https://evil.example/e.js" data-x="`, "DOMAIN_INVALID", ""},
		{"203.0.113.7", "DOMAIN_INVALID", ""},
		{"ftp://" + host, "DOMAIN_INVALID", ""},
		// * Names that never reach the public internet keep their own sentence, and carry no code.
		{"printer.local", "", "Domain must be a publicly reachable hostname"},
		{"db.internal", "", "Domain must be a publicly reachable hostname"},
		{"x.svc", "", "Domain must be a publicly reachable hostname"},
		{"secret.onion", "", "Domain must be a publicly reachable hostname"},
		{"router.home.arpa", "", "Domain must be a publicly reachable hostname"},
	}
	for _, tc := range refused {
		code, out := postSite(t, db, orgID, tc.typed)
		if code != http.StatusBadRequest || out.Code != tc.wantCode || (tc.wantError != "" && out.Error != tc.wantError) {
			t.Errorf("%q: code %d, answer %+v; want 400, code %q, error %q", tc.typed, code, out, tc.wantCode, tc.wantError)
		}
		if strings.Contains(out.Error, tc.typed) {
			t.Errorf("%q: the refusal echoes what was typed: %q", tc.typed, out.Error)
		}
	}
	var n int
	if err := db.DB().QueryRow(`SELECT count(*) FROM sites WHERE organization_id = $1`, orgID).Scan(&n); err != nil || n != 1 {
		t.Errorf("the team has %d site rows (%v), want the one that was added", n, err)
	}
}

func TestCreateSite_TheWWWTwinHoldsTheAddress(t *testing.T) {
	db := dbtesting.OpenDB(t)
	mine := dbtesting.SeedOrg(t, db)
	theirs := dbtesting.SeedOrg(t, db)
	tag := uuid.New().String()[:12]
	insert := func(orgID, domain string, deleted bool) {
		t.Helper()
		id := uuid.New().String()
		if _, err := db.DB().Exec(`
			INSERT INTO sites (id, user_id, organization_id, domain, name, slug, deleted_at)
			VALUES ($1, $2, $3, $4, 'Twin Test', $5, CASE WHEN $6::boolean THEN NOW() END)`,
			id, uuid.New().String(), orgID, domain, "twin-"+id, deleted); err != nil {
			t.Fatalf("seed %s: %v", domain, err)
		}
		t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM sites WHERE id = $1`, id) })
	}
	// * Registered with "www." before the address was read by the one definition (two sites in production are).
	insert(theirs, "www.their-"+tag+".example.com", false)
	insert(mine, "www.mine-"+tag+".example.com", false)
	insert(mine, "www.bin-"+tag+".example.com", true)
	insert(theirs, "www.theirbin-"+tag+".example.com", true)

	cases := []struct {
		typed, wantCode string
	}{
		// * The bare address of a site registered with "www." is the same address: no second site.
		{"their-" + tag + ".example.com", "DOMAIN_TAKEN"},
		{"www.their-" + tag + ".example.com", "DOMAIN_TAKEN"},
		{"mine-" + tag + ".example.com", "DOMAIN_TAKEN"},
		// * My own site that waits to be deleted is mine to restore or delete; another team's reads as taken.
		{"bin-" + tag + ".example.com", "DOMAIN_PENDING_DELETION"},
		{"theirbin-" + tag + ".example.com", "DOMAIN_TAKEN"},
	}
	for _, tc := range cases {
		code, out := postSite(t, db, mine, tc.typed)
		if code != http.StatusConflict || out.Code != tc.wantCode {
			t.Errorf("%q: code %d, answer %+v; want 409 %s", tc.typed, code, out, tc.wantCode)
		}
	}
	// * The control: an address nobody holds is added, so the refusals above are the twin's doing.
	if code, out := postSite(t, db, mine, "free-"+tag+".example.com"); code != http.StatusCreated {
		t.Errorf("a free address: code %d (%+v), want 201", code, out)
	}
}
