package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/ciphera/pulse-backend/internal/database"
)

// TestTheInstallCheckReadsTheSitesKey (R92, 10-12-2026): a check started from Settings judges the tag by the site's
// own key too, so a tag pasted before the site's address was changed (it names the old address, and carries the key)
// passes instead of reading as another site's. The key comes from the site's row, through startInstallCheck.
//
// MUTATION CHECK: start the check without the site's key and the tag fails as another site's.
func TestTheInstallCheckReadsTheSitesKey(t *testing.T) {
	const key = "0123456789abcdef"
	raw := json.RawMessage(`{"page":{"status":200,"ms":80,"error":null},
		"scripts":[{"url":"https://js.ciphera.net/script.js","status":200,"blockedReason":null,"error":null}],
		"sends":[{"kind":"event","method":"POST","parsed":true,"domain":"old-address.example","siteKey":"` + key + `","pageview":true}],
		"read":{"finalUrl":"https://ciphera.net/","tags":[{"src":"https://js.ciphera.net/script.js","domain":"old-address.example","siteKey":"` + key + `"}],
		"pulseConfig":false,"violations":[]}}`)
	orgID := "org-1"
	r, _ := icRouterFor(t, &icChecker{raw: raw}, "org-1", &database.Site{ID: icSiteID, Domain: "ciphera.net", OrganizationID: &orgID, SiteKey: key})
	if code, _ := icDo(r, http.MethodPost); code != http.StatusAccepted && code != http.StatusOK {
		t.Fatalf("start: %d", code)
	}
	st := icWaitFor(t, r, "done")
	if st.Passed == nil || !*st.Passed {
		t.Errorf("a tag naming an old address with the site's key: steps %+v, want passed", st.Steps)
	}
}
