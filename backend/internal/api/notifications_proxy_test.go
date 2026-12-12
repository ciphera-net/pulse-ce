//go:build !community

package api

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/iris"
	"github.com/gin-gonic/gin"
)

// The §7.3 preferences proxy: Account → Notifications reads and writes a
// person's email switches through these two routes. The in-app inbox routes
// and their tests went with the bell on 20-10-2026 (notifications are
// email-only). §7.4 still holds for what is left: an Iris outage is 503
// notifications_unavailable, never a fabricated document.

func proxyTestRouter(t *testing.T, irisURL string) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	client := iris.New(irisURL, "test-secret")
	r := gin.New()
	r.Use(func(c *gin.Context) { c.Set("userID", "11111111-1111-1111-1111-111111111111") })
	r.GET("/api/v1/notifications/preferences", GetPrefsHandler(client))
	// relay is nil: clearRelaySuppression short-circuits on it, which is the
	// local-development wiring and keeps these tests to the proxy's own wire.
	r.PUT("/api/v1/notifications/preferences", UpdatePrefsHandler(client, nil))
	return r
}

// irisReleaseAWire is a VERBATIM literal of Iris's preferences document as
// release A emits it (ciphera-net/iris, internal/api/preferences.go, the
// 21-09-2026 shape). It replaces the 31-08-2026 capture that used to live in
// testdata/: that document had no `critical`, and its in_app/digest/muted/
// retention_override_seconds were live settings rather than the constants they
// are now.
//
// 🔴 EVERY FIELD AFTER `stored` IS DELETED BY IRIS RELEASE B, and so is the
// whole recipient_preferences block. The proxy must therefore not depend on
// any of them — which is exactly what TestPrefsDocMatchesIrisRealWire and
// TestProxyPrefsPutForwardsOnlyEmail check, from the two opposite directions:
// the read passes them through without decoding them, and the write never
// sends them back.
const irisReleaseAWire = `{
  "product": "pulse",
  "recipient_preferences": {
    "timezone": null,
    "quiet_hours_start": null,
    "quiet_hours_end": null,
    "quiet_hours_mode": "defer",
    "digest_time": "09:00:00"
  },
  "categories": [
    {
      "category_id": "billing",
      "display_name": "Billing",
      "criticality": "critical",
      "suppressible": false,
      "critical": true,
      "default_email": true,
      "email": true,
      "stored": false,
      "unread_ttl_seconds": 7776000,
      "read_ttl_seconds": 2592000,
      "min_retention_seconds": 2592000,
      "digest_group": null,
      "default_in_app": true,
      "default_digest": false,
      "in_app": true,
      "digest": false,
      "muted": false,
      "retention_override_seconds": null
    },
    {
      "category_id": "site",
      "display_name": "Site activity",
      "criticality": "low",
      "suppressible": true,
      "critical": false,
      "default_email": true,
      "email": false,
      "stored": true,
      "unread_ttl_seconds": 5184000,
      "read_ttl_seconds": 1209600,
      "min_retention_seconds": 0,
      "digest_group": null,
      "default_in_app": true,
      "default_digest": false,
      "in_app": true,
      "digest": false,
      "muted": false,
      "retention_override_seconds": null
    }
  ]
}`

// TestProxyPrefsOutageIsA503 pins §7.4/A23 on the preferences read, with its
// n−1: an Iris that answers gives a 200 carrying its document. A fabricated
// default document would show every switch in a state nobody chose.
func TestProxyPrefsOutageIsA503(t *testing.T) {
	// Iris down: a closed port.
	dead := httptest.NewServer(http.HandlerFunc(nil))
	dead.Close()
	w := httptest.NewRecorder()
	proxyTestRouter(t, dead.URL).ServeHTTP(w, httptest.NewRequest("GET", "/api/v1/notifications/preferences", nil))
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("iris down: status %d, want 503 — a fabricated document is wrong data", w.Code)
	}
	if !strings.Contains(w.Body.String(), "notifications_unavailable") {
		t.Fatalf("iris down: body %q lacks the typed error", w.Body.String())
	}

	// n−1: an answering Iris is a 200 with its document.
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, irisReleaseAWire)
	}))
	defer up.Close()
	w2 := httptest.NewRecorder()
	proxyTestRouter(t, up.URL).ServeHTTP(w2, httptest.NewRequest("GET", "/api/v1/notifications/preferences", nil))
	if w2.Code != http.StatusOK || !strings.Contains(w2.Body.String(), `"category_id":"billing"`) {
		t.Fatalf("iris up: status %d body %s — must be 200 with the document", w2.Code, w2.Body.String())
	}
}

// TestProxyPrefsSendsTheProductParam pins the review's critical: Iris's
// preferences endpoints are per-product with NO default — a proxy that omits
// ?product=pulse 400s every settings read and write in production while a
// path-only stub stays green. The stub therefore asserts the QUERY.
func TestProxyPrefsSendsTheProductParam(t *testing.T) {
	sawProduct := false
	irisStub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("product") != "pulse" {
			t.Errorf("prefs call arrived without ?product=pulse: %s", r.URL.String())
			w.WriteHeader(400)
			return
		}
		sawProduct = true
		_, _ = w.Write([]byte(irisReleaseAWire))
	}))
	defer irisStub.Close()

	w := httptest.NewRecorder()
	proxyTestRouter(t, irisStub.URL).ServeHTTP(w, httptest.NewRequest("GET", "/api/v1/notifications/preferences", nil))
	if w.Code != 200 || !sawProduct {
		t.Fatalf("status %d sawProduct=%t body=%s", w.Code, sawProduct, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"category_id":"billing"`) {
		t.Fatalf("prefs wire shape wrong: %s", w.Body.String())
	}
}

// TestPrefsDocMatchesIrisRealWire pins the GET against release A's document.
//
// 🔑 THE CONTRACT IS "UNCHANGED", NOT "TRANSLATED". The old version of this
// test decoded the document into a Go struct and asserted a derived enum, and
// that struct is how the class of defect it was written for happened in the
// first place: irisPrefDoc once guessed an "effective" wrapper for the
// per-category booleans, the stub encoded the same guess, both stayed green,
// and the shipped GET decoded every boolean as false. A passthrough cannot
// have that bug, and this test is what says so — the whole document must come
// back, field for field, including every field the proxy has no struct for.
func TestPrefsDocMatchesIrisRealWire(t *testing.T) {
	irisStub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(irisReleaseAWire))
	}))
	defer irisStub.Close()

	w := httptest.NewRecorder()
	proxyTestRouter(t, irisStub.URL).ServeHTTP(w, httptest.NewRequest("GET", "/api/v1/notifications/preferences", nil))
	if w.Code != 200 {
		t.Fatalf("status %d body %s", w.Code, w.Body.String())
	}
	var want, got any
	if err := json.Unmarshal([]byte(irisReleaseAWire), &want); err != nil {
		t.Fatalf("literal does not decode: %v", err)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("proxy body does not decode: %v", err)
	}
	if !reflect.DeepEqual(want, got) {
		t.Fatalf("the proxy changed iris's document.\n got: %s\nwant: %s", w.Body.String(), irisReleaseAWire)
	}
}

// TestProxyPrefsPutForwardsOnlyEmail pins the write half of the release
// ordering (plan §6). Iris release A tolerates the retired fields; release B
// REJECTS them with a 400 on an unknown field. So the proxy sends the narrow
// body from the day it ships, and this test is what stops one being added back
// "because Iris still accepts it".
func TestProxyPrefsPutForwardsOnlyEmail(t *testing.T) {
	var forwarded []byte
	irisStub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			forwarded, _ = io.ReadAll(r.Body)
		}
		_, _ = w.Write([]byte(irisReleaseAWire))
	}))
	defer irisStub.Close()

	w := httptest.NewRecorder()
	req := httptest.NewRequest("PUT", "/api/v1/notifications/preferences",
		strings.NewReader(`{"categories":{"site":{"email":false}}}`))
	proxyTestRouter(t, irisStub.URL).ServeHTTP(w, req)
	if w.Code != 200 {
		t.Fatalf("status %d body %s", w.Code, w.Body.String())
	}
	if forwarded == nil {
		t.Fatal("iris never saw a PUT")
	}
	if string(forwarded) != `{"categories":{"site":{"email":false}}}` {
		t.Fatalf("forwarded body = %s, want {\"categories\":{\"site\":{\"email\":false}}}", forwarded)
	}
	// Named one by one, because each is a field release B deletes: a body
	// carrying any of them 400s the moment Iris B deploys.
	for _, gone := range []string{
		"recipient_preferences", "in_app", "digest", "muted", "retention_override_seconds",
	} {
		if strings.Contains(string(forwarded), gone) {
			t.Errorf("forwarded body still carries %q: %s", gone, forwarded)
		}
	}
	// The response is Iris's re-read document with ok beside it.
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("response does not decode: %v", err)
	}
	if body["ok"] != true {
		t.Errorf("response is missing ok:true — %s", w.Body.String())
	}
	if body["product"] != "pulse" {
		t.Errorf("response did not carry iris's re-read document — %s", w.Body.String())
	}
}

// TestProxyPrefsPutRejectsARetiredField is the n−1 of the test above: the
// proxy does not merely decline to FORWARD a retired field, it refuses the
// write. Silently dropping it would be a save the person watched succeed and
// the database never saw — the same class as ID's discarded email-change
// field, in the direction of the extra key rather than the missing one.
func TestProxyPrefsPutRejectsARetiredField(t *testing.T) {
	irisStub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			t.Error("a body carrying a retired field reached iris")
		}
		_, _ = w.Write([]byte(irisReleaseAWire))
	}))
	defer irisStub.Close()

	for _, body := range []string{
		`{"categories":{"site":{"email":false,"digest":true}}}`,
		`{"categories":{"site":{"email":false,"retention_override_seconds":60}}}`,
		`{"categories":{"site":{}}}`,
		`{"recipient_preferences":{"digest_time":"09:00"},"categories":{"site":{"email":true}}}`,
		`{"delivery_modes":{"site":"off"}}`,
		`{"categories":{}}`,
	} {
		w := httptest.NewRecorder()
		req := httptest.NewRequest("PUT", "/api/v1/notifications/preferences", strings.NewReader(body))
		proxyTestRouter(t, irisStub.URL).ServeHTTP(w, req)
		if w.Code != http.StatusBadRequest {
			t.Errorf("PUT %s: status %d, want 400 — %s", body, w.Code, w.Body.String())
		}
	}
}

// TestProxyPrefsPutSurfacesTheTriggerRefusal: switching email off for a locked
// category is refused by Iris's trigger, and the customer sees the trigger's
// own words. This layer holds no second copy of the rule to drift from it.
func TestProxyPrefsPutSurfacesTheTriggerRefusal(t *testing.T) {
	const refusal = "category billing is always on; email cannot be disabled for it"
	irisStub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			w.WriteHeader(http.StatusUnprocessableEntity)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"error": map[string]any{"code": "preference_refused", "message": refusal},
			})
			return
		}
		_, _ = w.Write([]byte(irisReleaseAWire))
	}))
	defer irisStub.Close()

	w := httptest.NewRecorder()
	req := httptest.NewRequest("PUT", "/api/v1/notifications/preferences",
		strings.NewReader(`{"categories":{"billing":{"email":false}}}`))
	proxyTestRouter(t, irisStub.URL).ServeHTTP(w, req)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("status %d, want 422 — %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), refusal) {
		t.Fatalf("the trigger's message did not survive: %s", w.Body.String())
	}
}
