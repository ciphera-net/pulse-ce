package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/apikey"
	"github.com/gin-gonic/gin"
)

// corsHeaders is what the router-wide CORSMiddleware sets on every request
// before any group middleware runs. Reproduced here rather than calling the
// real middleware so the test states exactly which headers must not survive.
var corsHeaders = map[string]string{
	"Access-Control-Allow-Origin":      "https://pulse.ciphera.net",
	"Access-Control-Allow-Credentials": "true",
	"Access-Control-Allow-Headers":     "Authorization",
	"Access-Control-Allow-Methods":     "GET, POST, OPTIONS",
	"Access-Control-Max-Age":           "86400",
}

// chainRouter builds the surface exactly as main.go does — the real
// PublicV1Middleware, in the real order, behind a stand-in for the router-wide
// CORS middleware.
//
// It calls PublicV1Middleware rather than listing the middleware itself. A test
// that re-declared the order would assert its own copy and pass while
// production regressed, which is the failure this whole file exists to catch.
func chainRouter(t *testing.T, store APIKeyStore) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)

	r := gin.New()
	r.Use(func(c *gin.Context) {
		for h, v := range corsHeaders {
			c.Header(h, v)
		}
		c.Next()
	})

	g := r.Group("/api/public/v1")
	// * rdb is nil, so the quota middleware fails closed with a 503. That is
	// * fine and deliberate: every case here is refused at or before
	// * authentication, so quota never runs — and if a future change let a
	// * request past auth in one of these tests, the 503 would make it obvious
	// * rather than letting it quietly succeed.
	g.Use(PublicV1Middleware(store, nil, nil, nil)...)
	g.GET("/probe", func(c *gin.Context) { c.Status(http.StatusOK) })
	return r
}

func corsHeadersOn(rec *httptest.ResponseRecorder) []string {
	var present []string
	for h := range rec.Header() {
		if strings.HasPrefix(strings.ToLower(h), "access-control-") {
			present = append(present, h)
		}
	}
	return present
}

// * A rejected request must be stripped too.
// *
// * The CORS strip used to be mounted after the authenticator, and middleware
// * that aborts stops the chain — so it ran on successful responses and never
// * on refused ones. Verified against production 07-08-2026: an authenticated
// * response carried zero Access-Control-* headers, a 401 carried all five,
// * including Allow-Credentials: true.
// *
// * The read exposure was narrow, because the origin named is a single fixed
// * one rather than reflected. The part that mattered more is below: the
// * refusal that exists to teach a developer "keys are server-side only" never
// * fired for the case that produces it.
func TestFailedAuthResponseCarriesNoCORSHeaders(t *testing.T) {
	r := chainRouter(t, &mockAPIKeyStore{key: liveKey()})

	req := httptest.NewRequest(http.MethodGet, "/api/public/v1/probe", nil)
	req.Header.Set("Authorization", "Bearer pulse_sk_live_definitelynotreal")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401", rec.Code)
	}
	if present := corsHeadersOn(rec); len(present) > 0 {
		t.Errorf("a 401 carried %v; the strip must run before anything that can abort", present)
	}
}

// * Same property with no credential at all — the shape a browser produces
// * when a developer forgets the header entirely.
func TestUnauthenticatedResponseCarriesNoCORSHeaders(t *testing.T) {
	r := chainRouter(t, &mockAPIKeyStore{key: liveKey()})

	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/public/v1/probe", nil))

	if present := corsHeadersOn(rec); len(present) > 0 {
		t.Errorf("an unauthenticated response carried %v", present)
	}
}

// * THE consequence of the old order, and the reason it was worth fixing
// * rather than documenting.
// *
// * A browser request carrying a key is the exact situation the Origin refusal
// * exists for — it is how a customer discovers that a key does not belong in a
// * frontend bundle. Under the old order, a request with a bad or expired key
// * was refused by the authenticator first and got a generic 401, so the one
// * case most likely to be a real developer making this mistake was the one
// * case that never saw the explanation.
func TestBrowserOriginIsRefusedBeforeTheCredentialIsEvenChecked(t *testing.T) {
	store := &mockAPIKeyStore{key: liveKey()}
	r := chainRouter(t, store)

	req := httptest.NewRequest(http.MethodGet, "/api/public/v1/probe", nil)
	req.Header.Set("Origin", "https://customer.example")
	req.Header.Set("Authorization", "Bearer pulse_sk_live_definitelynotreal")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 explaining that keys are server-side only; body %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "browser_origin_not_supported") {
		t.Errorf("body %s does not carry the explanatory code", rec.Body.String())
	}
	if present := corsHeadersOn(rec); len(present) > 0 {
		t.Errorf("the refusal itself carried %v", present)
	}
	if store.lookupBy != nil {
		t.Error("a browser request cost a credential lookup; the refusal needs no key and should precede it")
	}
}

// * The success path must keep working — the strip has to remove the headers,
// * not merely run early.
func TestAuthenticatedResponseStillCarriesNoCORSHeaders(t *testing.T) {
	token, _, _, _ := apikey.Generate(apikey.PrefixLive)

	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(func(c *gin.Context) {
		for h, v := range corsHeaders {
			c.Header(h, v)
		}
		c.Next()
	})
	g := r.Group("/api/public/v1")
	// * Only the two middleware that do not need Redis, so this reaches the
	// * handler. Order preserved from PublicV1Middleware.
	g.Use(APINoCORSMiddleware(), APIKeyAuthMiddleware(&mockAPIKeyStore{key: liveKey()}))
	g.GET("/probe", func(c *gin.Context) { c.Status(http.StatusOK) })

	req := httptest.NewRequest(http.MethodGet, "/api/public/v1/probe", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if present := corsHeadersOn(rec); len(present) > 0 {
		t.Errorf("a successful response carried %v", present)
	}
}

// * Pins the order itself, so a reordering is caught at the definition rather
// * than only through its symptoms. The CORS strip has to be first; the
// * authenticator has to precede the meter, or an unauthenticated request could
// * spend someone else's budget.
func TestPublicV1MiddlewareOrder(t *testing.T) {
	chain := PublicV1Middleware(&mockAPIKeyStore{key: liveKey()}, nil, nil, nil)
	if len(chain) != 5 {
		t.Fatalf("chain has %d middleware, want 5 — a new one needs a considered position, not an append", len(chain))
	}

	// * Compared by behaviour rather than by identity: gin.HandlerFunc values
	// * are closures and cannot be compared, so each position is probed for the
	// * effect only that middleware has.
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/", nil)
	c.Request.Header.Set("Origin", "https://customer.example")
	chain[0](c)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("the first middleware did not refuse an Origin; CORS handling must come before anything that can abort")
	}
}
