package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/sitepicture"
	"github.com/gin-gonic/gin"
)

// picDrawer stands in for the picture runner: every target is drawn as the same real picture, in the simple form the
// runner's client answers (internal/sitepicture/webp.go), and recorded.
type picDrawer struct {
	mu    sync.Mutex
	asked []string
}

var picBytes = func() []byte {
	b, err := os.ReadFile("../sitepicture/testdata/simple-first-screen.webp")
	if err != nil {
		panic(err)
	}
	return b
}()

func (d *picDrawer) Draw(_ context.Context, target string) ([]byte, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.asked = append(d.asked, target)
	return picBytes, nil
}

func (d *picDrawer) calls() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.asked...)
}

type picEnv struct {
	*slaEnv
	pics   *sitepicture.Service
	drawer *picDrawer
}

// newPicEnv is the look-up's two doors (newSLAEnv's team, looker and Redis) with pictures, and the two picture routes.
func newPicEnv(t *testing.T) *picEnv {
	t.Helper()
	base := newSLAEnv(t)
	drawer := &picDrawer{}
	pics := sitepicture.New(base.rdb, base.flags, drawer)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go pics.Run(ctx)
	resolver := ssResolver{
		"example.com":     {"93.184.215.14"},
		"www.onlywww.org": {"93.184.215.15"},
		"moved.net":       {"1.1.1.1"},
		"down.com":        {"1.1.1.1"},
		"www.down.com":    {"1.1.1.1"},
	}
	r := gin.New()
	env := &picEnv{slaEnv: base, pics: pics, drawer: drawer}
	r.Use(func(c *gin.Context) {
		if base.person != "" {
			c.Set("userID", base.person)
		}
		if base.team != "" {
			c.Set("organizationID", base.team)
		}
		if base.role != "" {
			c.Set("roleID", base.role)
		}
		c.Next()
	})
	r.POST("/api/v1/sites/lookup", SiteLookupAppHandler(base.book, base.flags, base.rdb, base.looker, resolver, pics))
	r.POST("/api/v1/sites/lookup/picture", SiteLookupAppPictureHandler(pics))
	if !MountSiteLookup(r, base.flags, base.rdb, base.looker, resolver, func(c *gin.Context) { c.Next() },
		SiteLookupOrigins("https://id.ciphera.net"), pics) {
		t.Fatal("the public route was not mounted")
	}
	base.r = r
	return env
}

func (e *picEnv) post(path, origin string, body any) *httptest.ResponseRecorder {
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	if origin != "" {
		req.Header.Set("Origin", origin)
	}
	req.RemoteAddr = "203.0.113.7:1234"
	w := httptest.NewRecorder()
	e.r.ServeHTTP(w, req)
	return w
}

func (e *picEnv) publicLook(t *testing.T, site string, picture bool) SiteLookupAnswer {
	t.Helper()
	w := e.post(PathSiteLookup, "https://id.ciphera.net", map[string]any{"site": site, "picture": picture})
	if w.Code != http.StatusOK {
		t.Fatalf("public look at %q: %d %s", site, w.Code, w.Body.String())
	}
	var ans SiteLookupAnswer
	_ = json.Unmarshal(w.Body.Bytes(), &ans)
	return ans
}

func (e *picEnv) appLook(t *testing.T, site string, picture bool) SiteLookupAppAnswer {
	t.Helper()
	w := e.post("/api/v1/sites/lookup", "", map[string]any{"site": site, "picture": picture})
	if w.Code != http.StatusOK {
		t.Fatalf("app look at %q: %d %s", site, w.Code, w.Body.String())
	}
	var ans SiteLookupAppAnswer
	_ = json.Unmarshal(w.Body.Bytes(), &ans)
	return ans
}

// waitReady asks with ticket at path until it answers 200 (the worker draws in the background), at most 5 s.
func (e *picEnv) waitReady(t *testing.T, path, origin, ticket string) *httptest.ResponseRecorder {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		w := e.post(path, origin, map[string]string{"ticket": ticket})
		if w.Code != http.StatusAccepted || time.Now().After(deadline) {
			return w
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestSitePicture_TheSignUpPageGetsATicketOnlyWhenItAsks(t *testing.T) {
	env := newPicEnv(t)
	if ans := env.publicLook(t, "example.com", false); ans.Status != "found" || ans.Picture != "" {
		t.Errorf("a look that did not ask: %+v, want found with no picture", ans)
	}
	if len(env.drawer.calls()) != 0 {
		t.Fatalf("a look that did not ask drew %v", env.drawer.calls())
	}
	ans := env.publicLook(t, "example.com", true)
	if ans.Status != "found" || len(ans.Picture) != 22 {
		t.Fatalf("a look that asked: %+v, want found with a ticket", ans)
	}
	w := env.waitReady(t, PathSiteLookupPicture, "https://id.ciphera.net", ans.Picture)
	if w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), picBytes) {
		t.Fatalf("the ticket answers %d with %d bytes, want 200 with the picture", w.Code, w.Body.Len())
	}
	if got := env.drawer.calls(); len(got) != 1 || got[0] != "https://example.com/" {
		t.Errorf("drawn %v, want [https://example.com/]", got)
	}
}

// The picture is a stranger's page as drawn: an image and nothing else, kept by nobody between us and the page.
func TestSitePicture_TheAnswerIsAnImageNothingCanRunIn(t *testing.T) {
	env := newPicEnv(t)
	ans := env.publicLook(t, "example.com", true)
	w := env.waitReady(t, PathSiteLookupPicture, "https://id.ciphera.net", ans.Picture)
	for header, want := range map[string]string{
		"Content-Type":                 "image/webp",
		"Cache-Control":                "private, no-store",
		"X-Content-Type-Options":       "nosniff",
		"Content-Security-Policy":      "default-src 'none'",
		"Cross-Origin-Resource-Policy": "same-site",
	} {
		if got := w.Header().Get(header); got != want {
			t.Errorf("%s = %q, want %q", header, got, want)
		}
	}
}

// A ticket is one asker's: the cache that answers everybody never holds one, and a kept answer gets a fresh ticket.
func TestSitePicture_TheTicketIsNeverKeptWithTheAnswer(t *testing.T) {
	env := newPicEnv(t)
	first := env.publicLook(t, "example.com", true)
	raw, err := env.mr.Get(siteLookupCachePrefix + siteScanHostKey("example.com"))
	if err != nil {
		t.Fatalf("the answer was not kept: %v", err)
	}
	if strings.Contains(raw, first.Picture) || strings.Contains(raw, `"picture"`) {
		t.Errorf("the kept answer holds a ticket: %s", raw)
	}
	second := env.publicLook(t, "example.com", true)
	if second.Picture == "" || second.Picture == first.Picture {
		t.Errorf("the kept answer's look got ticket %q (first %q), want a fresh one", second.Picture, first.Picture)
	}
}

// The picture is drawn where the look's visit ended: a site on www. only, a redirect to another domain.
func TestSitePicture_DrawnWhereTheVisitEnded(t *testing.T) {
	env := newPicEnv(t)
	for site, want := range map[string]string{"onlywww.org": "https://www.onlywww.org/", "moved.net": "https://www.elsewhere.io/"} {
		ans := env.publicLook(t, site, true)
		if w := env.waitReady(t, PathSiteLookupPicture, "https://id.ciphera.net", ans.Picture); w.Code != http.StatusOK {
			t.Fatalf("%s: the ticket answers %d", site, w.Code)
		}
		found := false
		for _, got := range env.drawer.calls() {
			found = found || got == want
		}
		if !found {
			t.Errorf("%s: drawn %v, want %s among them", site, env.drawer.calls(), want)
		}
	}
	// * A kept answer remembers where its visit ended, so its picture is drawn there too.
	env2 := newPicEnv(t)
	env2.publicLook(t, "onlywww.org", false)
	ans := env2.publicLook(t, "onlywww.org", true)
	if w := env2.waitReady(t, PathSiteLookupPicture, "https://id.ciphera.net", ans.Picture); w.Code != http.StatusOK ||
		len(env2.drawer.calls()) != 1 || env2.drawer.calls()[0] != "https://www.onlywww.org/" {
		t.Errorf("from a kept answer: %d, drawn %v; want https://www.onlywww.org/", w.Code, env2.drawer.calls())
	}
}

func TestSitePicture_NothingIsDrawnForAnAddressThatGaveNoAnswer(t *testing.T) {
	env := newPicEnv(t)
	if ans := env.publicLook(t, "down.com", true); ans.Status != "unreachable" || ans.Picture != "" {
		t.Errorf("answer %+v, want unreachable with no picture", ans)
	}
	// * An answer kept before pictures existed does not say where its visit ended: no picture is drawn from it.
	old, _ := json.Marshal(SiteLookupAnswer{Status: "found", Host: "example.com", Name: "Example"})
	env.mr.Set(siteLookupCachePrefix+siteScanHostKey("example.com"), string(old))
	if ans := env.publicLook(t, "example.com", true); ans.Status != "found" || ans.Picture != "" {
		t.Errorf("from an answer kept before pictures: %+v, want found with no picture", ans)
	}
	time.Sleep(50 * time.Millisecond)
	if got := env.drawer.calls(); len(got) != 0 {
		t.Errorf("drawn %v, want nothing", got)
	}
}

func TestSitePicture_ThePublicRouteKeepsTheLooksRules(t *testing.T) {
	env := newPicEnv(t)
	ans := env.publicLook(t, "example.com", true)
	if w := env.post(PathSiteLookupPicture, "https://evil.example", map[string]string{"ticket": ans.Picture}); w.Code != http.StatusForbidden {
		t.Errorf("another site's page: %d, want 403", w.Code)
	}
	req := httptest.NewRequest(http.MethodPost, PathSiteLookupPicture, strings.NewReader("ticket="+ans.Picture))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	env.r.ServeHTTP(w, req)
	if w.Code != http.StatusUnsupportedMediaType {
		t.Errorf("a form post: %d, want 415", w.Code)
	}
	for _, body := range []any{map[string]string{}, map[string]string{"ticket": ""}, "not an object"} {
		if w := env.post(PathSiteLookupPicture, "https://id.ciphera.net", body); w.Code != http.StatusBadRequest {
			t.Errorf("body %v: %d, want 400", body, w.Code)
		}
	}
	if w := env.post(PathSiteLookupPicture, "https://id.ciphera.net", map[string]string{"ticket": "AAAAAAAAAAAAAAAAAAAAAA"}); w.Code != http.StatusNotFound {
		t.Errorf("a made-up ticket: %d, want 404", w.Code)
	}
	// * No Origin at all is not a browser on another site's page: it is answered like anybody.
	if w := env.waitReady(t, PathSiteLookupPicture, "", ans.Picture); w.Code != http.StatusOK {
		t.Errorf("without an Origin: %d, want 200", w.Code)
	}
}

func TestSitePicture_TheAppDoorIsThePersonsAlone(t *testing.T) {
	env := newPicEnv(t)
	if ans := env.appLook(t, "example.com", false); ans.Look == nil || ans.Look.Picture != "" {
		t.Errorf("a look that did not ask: %+v, want no picture", ans.Look)
	}
	ans := env.appLook(t, "example.com", true)
	if ans.Add != "ok" || ans.Look == nil || ans.Look.Status != "found" || len(ans.Look.Picture) != 22 {
		t.Fatalf("a look that asked: %+v (look %+v), want a ticket", ans, ans.Look)
	}
	ticket := ans.Look.Picture
	if w := env.waitReady(t, "/api/v1/sites/lookup/picture", "", ticket); w.Code != http.StatusOK || !bytes.Equal(w.Body.Bytes(), picBytes) {
		t.Fatalf("the person: %d, want 200 with the picture", w.Code)
	}
	env.person = "99999999-9999-4999-8999-999999999999"
	if w := env.post("/api/v1/sites/lookup/picture", "", map[string]string{"ticket": ticket}); w.Code != http.StatusNotFound {
		t.Errorf("another person: %d, want 404", w.Code)
	}
	env.person = ""
	if w := env.post("/api/v1/sites/lookup/picture", "", map[string]string{"ticket": ticket}); w.Code != http.StatusUnauthorized {
		t.Errorf("nobody signed in: %d, want 401", w.Code)
	}
	// * The app's ticket opens nothing at the public door.
	if w := env.post(PathSiteLookupPicture, "https://id.ciphera.net", map[string]string{"ticket": ticket}); w.Code != http.StatusNotFound {
		t.Errorf("the app's ticket at the public door: %d, want 404", w.Code)
	}
}

// Only an address the team can add is looked at, so only that one can have a picture.
func TestSitePicture_NoPictureForAnAddressThatCannotBeAdded(t *testing.T) {
	env := newPicEnv(t)
	for _, site := range []string{"mine.com", "theirs.com", "binned.com"} {
		if ans := env.appLook(t, site, true); ans.Look != nil {
			t.Errorf("%s: answer %+v carries a look", site, ans)
		}
	}
	time.Sleep(50 * time.Millisecond)
	if got := env.drawer.calls(); len(got) != 0 {
		t.Errorf("drawn %v, want nothing", got)
	}
}

func TestSitePicture_TheSwitchStopsPicturesButNotTheLook(t *testing.T) {
	env := newPicEnv(t)
	env.flags.Set(features.SitePictureDisabled, true)
	if ans := env.publicLook(t, "example.com", true); ans.Status != "found" || ans.Picture != "" {
		t.Errorf("public, switch engaged: %+v, want found with no picture", ans)
	}
	if ans := env.appLook(t, "example.com", true); ans.Look == nil || ans.Look.Status != "found" || ans.Look.Picture != "" {
		t.Errorf("app, switch engaged: %+v, want found with no picture", ans.Look)
	}
	time.Sleep(50 * time.Millisecond)
	if got := env.drawer.calls(); len(got) != 0 {
		t.Errorf("drawn %v with the switch engaged", got)
	}
}

// Without a picture runner the picture routes do not exist and the looks answer as before.
func TestSitePicture_NoRunnerNoRoutes(t *testing.T) {
	env := newSLAEnv(t)
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, PathSiteLookupPicture, strings.NewReader(`{"ticket":"AAAAAAAAAAAAAAAAAAAAAA"}`))
	req.Header.Set("Content-Type", "application/json")
	env.r.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound || strings.Contains(w.Body.String(), "none") {
		t.Errorf("the picture route without a runner: %d %q, want the router's 404", w.Code, w.Body.String())
	}
	body, _ := json.Marshal(map[string]any{"site": "example.com", "picture": true})
	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, PathSiteLookup, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	env.r.ServeHTTP(w, req)
	var ans SiteLookupAnswer
	_ = json.Unmarshal(w.Body.Bytes(), &ans)
	if w.Code != http.StatusOK || ans.Status != "found" || ans.Picture != "" {
		t.Errorf("a look asking for a picture without a runner: %d %+v, want found with none", w.Code, ans)
	}
}

func TestCORSMiddleware_ThePicturePathAnswersTheLooksOrigins(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{FrontendURL: "https://pulse.ciphera.net", CORSOrigin: "https://pulse.ciphera.net", SiteLookupOrigins: "https://id.ciphera.net"}
	r := gin.New()
	r.Use(CORSMiddleware(cfg, features.Off()))
	r.POST(PathSiteLookupPicture, func(c *gin.Context) { c.Status(http.StatusOK) })
	for origin, want := range map[string]string{"https://id.ciphera.net": "https://id.ciphera.net", "https://evil.example": "", "https://pulse.ciphera.net": ""} {
		req := httptest.NewRequest(http.MethodOptions, PathSiteLookupPicture, nil)
		req.Header.Set("Origin", origin)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		if got := w.Header().Get("Access-Control-Allow-Origin"); got != want {
			t.Errorf("preflight from %s: Allow-Origin = %q, want %q", origin, got, want)
		}
		if got := w.Header().Get("Access-Control-Allow-Credentials"); got != "" {
			t.Errorf("preflight from %s: Allow-Credentials = %q, want none", origin, got)
		}
	}
}
