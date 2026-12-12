package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
)

// rawAnswer is one response as a comparable value: the status, every header, the body.
type rawAnswer struct {
	status int
	header string // fmt prints a map in key order, so equal maps print equal
	body   string
}

func (a rawAnswer) String() string { return fmt.Sprintf("%d %s %q", a.status, a.header, a.body) }

func serveRaw(h http.Handler, method, target string, hdr map[string]string) rawAnswer {
	req := httptest.NewRequest(method, target, strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return rawAnswer{w.Code, fmt.Sprint(w.Header()), w.Body.String()}
}

// unmountedPath is a path no test router mounts anything on.
const unmountedPath = "/never-mounted/anywhere"

// assertSameAsUnmounted fails unless method path answers, on this router in this state, byte for
// byte what a path nothing is mounted on answers: the same status, the same headers (whatever the
// global middleware set), the same body. It returns that answer so a caller can check what it is.
func assertSameAsUnmounted(t *testing.T, h http.Handler, method, path string, hdr map[string]string) rawAnswer {
	t.Helper()
	control := serveRaw(h, method, unmountedPath, hdr)
	if got := serveRaw(h, method, path, hdr); got != control {
		t.Errorf("%s %s is distinguishable from an unmounted path:\n got  %s\n want %s", method, path, got, control)
	}
	return control
}

// assertAnswersAsUnmounted is assertSameAsUnmounted for a request the router itself answers: it
// also requires the control to be gin's plain 404. Without that the comparison could pass between
// two wrong answers.
func assertAnswersAsUnmounted(t *testing.T, h http.Handler, method, path string, hdr map[string]string) {
	t.Helper()
	control := assertSameAsUnmounted(t, h, method, path, hdr)
	if control.status != http.StatusNotFound || control.body != "404 page not found" {
		t.Fatalf("the control (%s %s) is not gin's 404: %s", method, unmountedPath, control)
	}
}

// gateRouter is a router shaped like the server's: global middleware that sets headers before the
// route runs (security headers, an origin allow-list), then a surface mounted behind the gate.
func gateRouter(flags features.Flags, failClosed bool, behind ...gin.HandlerFunc) (*gin.Engine, *atomic.Int32) {
	gin.SetMode(gin.TestMode)
	var ran atomic.Int32
	r := gin.New()
	r.Use(CORSMiddleware(&config.Config{FrontendURL: "https://pulse.test"}, flags), SecurityHeadersMiddleware())
	g := r.Group("", KillSwitchGate(flags, "test-surface-disabled", failClosed))
	g.Use(behind...)
	handler := func(c *gin.Context) { ran.Add(1); c.JSON(http.StatusOK, gin.H{"served": true}) }
	g.GET("/surface/a", handler)
	g.POST("/surface/a", handler)
	g.DELETE("/surface/b/:id", handler)
	return r, &ran
}

// 🔑 Engaged, the surface is the router's own 404 and nothing behind the gate runs: not the handler
// and not the middleware in front of it, which would answer 401 to a request that must be a 404.
func TestKillSwitchGateAnswersLikeAnUnmountedPath(t *testing.T) {
	flags := featurestest.New()
	var behind atomic.Int32
	auth := func(c *gin.Context) { behind.Add(1); c.AbortWithStatus(http.StatusUnauthorized) }
	r, ran := gateRouter(flags, features.FailOpen, auth)

	// * Not engaged: the request reaches what is behind the gate.
	if got := serveRaw(r, http.MethodGet, "/surface/a", nil); got.status != http.StatusUnauthorized || behind.Load() != 1 {
		t.Fatalf("not engaged: %s (behind ran %d times), want the middleware behind the gate to answer", got, behind.Load())
	}

	flags.Set("test-surface-disabled", true)
	behind.Store(0)
	for _, route := range []struct{ method, path string }{
		{http.MethodGet, "/surface/a"}, {http.MethodPost, "/surface/a"}, {http.MethodDelete, "/surface/b/42"},
	} {
		for _, hdr := range []map[string]string{nil, {"Origin": "https://assistant.example"}, {"Authorization": "Bearer x"}} {
			assertAnswersAsUnmounted(t, r, route.method, route.path, hdr)
		}
	}
	if behind.Load() != 0 || ran.Load() != 0 {
		t.Errorf("engaged, the surface still ran: middleware %d times, handler %d times", behind.Load(), ran.Load())
	}
	// * A method nothing is registered for was never the surface's, and is unchanged.
	assertAnswersAsUnmounted(t, r, http.MethodPut, "/surface/a", nil)

	// * Disengaged again: served, with nothing latched.
	flags.Set("test-surface-disabled", false)
	if got := serveRaw(r, http.MethodGet, "/surface/a", nil); got.status != http.StatusUnauthorized {
		t.Errorf("after the switch was released: %s, want the surface back", got)
	}
}

// The mode is what the call site chose, and it only matters until the rules have loaded.
func TestKillSwitchGateFailMode(t *testing.T) {
	for _, tc := range []struct {
		name       string
		failClosed bool
		ready      bool
		engaged    bool // the flag, as Unleash will have it once loaded
		served     bool
	}{
		{"fail open, rules not loaded, flag engaged: served", features.FailOpen, false, true, true},
		{"fail open, rules not loaded, flag clear: served", features.FailOpen, false, false, true},
		{"fail closed, rules not loaded, flag clear: stopped", features.FailClosed, false, false, false},
		{"fail closed, rules not loaded, flag engaged: stopped", features.FailClosed, false, true, false},
		{"fail open, loaded, flag engaged: stopped", features.FailOpen, true, true, false},
		{"fail closed, loaded, flag engaged: stopped", features.FailClosed, true, true, false},
		{"fail open, loaded, flag clear: served", features.FailOpen, true, false, true},
		{"fail closed, loaded, flag clear: served", features.FailClosed, true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			flags := featurestest.New()
			flags.Set("test-surface-disabled", tc.engaged)
			flags.SetReady(tc.ready)
			r, ran := gateRouter(flags, tc.failClosed)
			got := serveRaw(r, http.MethodGet, "/surface/a", nil)
			if tc.served {
				if got.status != http.StatusOK || ran.Load() != 1 {
					t.Errorf("want served, got %s", got)
				}
				return
			}
			if ran.Load() != 0 {
				t.Errorf("the handler ran though the switch is engaged")
			}
			assertAnswersAsUnmounted(t, r, http.MethodGet, "/surface/a", nil)
		})
	}
}

// countingFlags counts the questions put to the switch.
type countingFlags struct {
	features.Flags
	asked atomic.Int32
}

func (c *countingFlags) Disabled(flag string, failClosed bool) bool {
	c.asked.Add(1)
	return c.Flags.Disabled(flag, failClosed)
}

// scriptedFlags answers a kill switch from a list, one answer per question, the last one
// repeating: a switch that is flipped while a request is in flight.
type scriptedFlags struct {
	features.Flags
	mu      sync.Mutex
	answers []bool
	asked   int
}

func (s *scriptedFlags) Disabled(string, bool) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.asked
	if i >= len(s.answers) {
		i = len(s.answers) - 1
	}
	s.asked++
	return s.answers[i]
}

// 🔑 One request gets ONE answer from the switch, however many middleware consult it. CORS (global,
// before routing) and the gate (on the route) both ask for the MCP discovery documents, and a flip
// between their two questions must not hand a request the any-origin headers of a served surface
// with a 404 body, or the other way round.
func TestKillSwitchIsAskedOncePerRequest(t *testing.T) {
	cfg := &config.Config{FrontendURL: "https://pulse.test"}
	build := func(flags features.Flags) *gin.Engine {
		gin.SetMode(gin.TestMode)
		r := gin.New()
		r.Use(CORSMiddleware(cfg, flags))
		g := r.Group("", KillSwitchGate(flags, features.MCPDisabled, features.FailOpen))
		g.GET(mcpASMetaPath, func(c *gin.Context) { c.JSON(http.StatusOK, gin.H{"served": true}) })
		return r
	}
	hdr := map[string]string{"Origin": "https://assistant.example"}

	counting := &countingFlags{Flags: featurestest.New()}
	if got := serveRaw(build(counting), http.MethodGet, mcpASMetaPath, hdr); got.status != http.StatusOK {
		t.Fatalf("setup: %s", got)
	}
	if n := counting.asked.Load(); n != 1 {
		t.Errorf("a discovery request asked the switch %d times, want once (CORS and the gate share the answer)", n)
	}

	// * Not engaged on the first question, engaged on every later one: the request was served as a
	// * served surface, with the any-origin header CORS decided on, and not half and half.
	served := serveRaw(build(&scriptedFlags{answers: []bool{false, true}}), http.MethodGet, mcpASMetaPath, hdr)
	if served.status != http.StatusOK || !strings.Contains(served.header, "Access-Control-Allow-Origin:[*]") {
		t.Errorf("a request that saw the switch clear got %s", served)
	}
	// * And the other way: engaged on the first question, clear on the next. CORS took the ordinary
	// * branch, so the gate must answer 404 and not serve with ordinary headers.
	stopped := build(&scriptedFlags{answers: []bool{true, false}})
	if got := serveRaw(stopped, http.MethodGet, mcpASMetaPath, hdr); got.status != http.StatusNotFound || got.body != "404 page not found" ||
		strings.Contains(got.header, "Access-Control-Allow-Origin:[*]") {
		t.Errorf("a request that saw the switch engaged got %s", got)
	}
}

// A gate without Flags would never engage: a kill switch that cannot be flipped is worse than a
// server that does not start.
func TestKillSwitchWiringRefusesNilFlags(t *testing.T) {
	for name, build := range map[string]func(){
		"KillSwitchGate": func() { KillSwitchGate(nil, "x-disabled", features.FailOpen) },
		"CORSMiddleware": func() { CORSMiddleware(&config.Config{}, nil) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s accepted nil Flags", name)
				}
			}()
			build()
		}()
	}
}

// 🔴 The one place a gated surface can be told apart from an unmounted one, pinned so it stays a
// decision. gin redirects a trailing-slash variant of a REGISTERED path to the registered path
// before any middleware runs, so with the switch engaged "POST /surface/a/" is that redirect, and
// the 404 is the next request. No handler of the surface runs, which is what the gate is for; the
// redirect names a path the discovery documents already publish.
func TestKillSwitchGateTrailingSlashIsTheEnginesRedirect(t *testing.T) {
	flags := featurestest.New()
	flags.Set("test-surface-disabled", true)
	r, ran := gateRouter(flags, features.FailOpen)

	redirected := serveRaw(r, http.MethodPost, "/surface/a/", nil)
	if redirected.status != http.StatusTemporaryRedirect {
		t.Fatalf("POST /surface/a/ = %s, want gin's 307 to the registered path", redirected)
	}
	if ran.Load() != 0 {
		t.Error("the redirect ran a handler of the surface")
	}
	assertAnswersAsUnmounted(t, r, http.MethodPost, "/surface/a", nil)
}
