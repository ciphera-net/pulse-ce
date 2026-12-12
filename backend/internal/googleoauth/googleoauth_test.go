package googleoauth

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeGoogle is Google's OAuth endpoints, answering from testdata. Every request is recorded so a test
// can assert what was sent (and that no secret travelled in a URL).
type fakeGoogle struct {
	t   *testing.T
	srv *httptest.Server
	mu  sync.Mutex
	// answers maps a path to (status, fixture file or raw body).
	answers map[string]answer
	seen    []seenRequest
	// stall, when set, makes every request wait this long before answering.
	stall time.Duration
}

type answer struct {
	status  int
	fixture string
	raw     []byte
}

type seenRequest struct {
	path, rawQuery, auth string
	form                 url.Values
}

func newFakeGoogle(t *testing.T) *fakeGoogle {
	t.Helper()
	f := &fakeGoogle{t: t, answers: map[string]answer{}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		f.mu.Lock()
		f.seen = append(f.seen, seenRequest{path: r.URL.Path, rawQuery: r.URL.RawQuery, auth: r.Header.Get("Authorization"), form: r.PostForm})
		a, ok := f.answers[r.URL.Path]
		stall := f.stall
		f.mu.Unlock()
		if stall > 0 {
			select {
			case <-time.After(stall):
			case <-r.Context().Done():
				return
			}
		}
		if !ok {
			http.NotFound(w, r)
			return
		}
		body := a.raw
		if a.fixture != "" {
			var err error
			body, err = os.ReadFile(filepath.Join("testdata", a.fixture))
			if err != nil {
				t.Errorf("fixture %s: %v", a.fixture, err)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(a.status)
		_, _ = w.Write(body)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeGoogle) on(path string, status int, fixture string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answers[path] = answer{status: status, fixture: fixture}
}

func (f *fakeGoogle) onRaw(path string, status int, body []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.answers[path] = answer{status: status, raw: body}
}

func (f *fakeGoogle) client() *Client {
	return NewWithEndpoints("client-id.apps.googleusercontent.com", "client-secret-value", Endpoints{
		Auth:     f.srv.URL + "/o/oauth2/v2/auth",
		Token:    f.srv.URL + "/token",
		Revoke:   f.srv.URL + "/revoke",
		UserInfo: f.srv.URL + "/v1/userinfo",
	}, f.srv.Client())
}

func (f *fakeGoogle) requests() []seenRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]seenRequest(nil), f.seen...)
}

func TestAuthCodeURLAsksForOfflineConsent(t *testing.T) {
	c := New("cid", "secret")
	raw := c.AuthCodeURL("https://pulse.example.test/api/v1/integrations/ga4/callback", "state-jwt",
		[]string{ScopeAnalyticsReadonly, "openid", "email"})
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if u.Scheme+"://"+u.Host+u.Path != "https://accounts.google.com/o/oauth2/v2/auth" {
		t.Fatalf("auth endpoint %q", u.Host+u.Path)
	}
	q := u.Query()
	want := map[string]string{
		"client_id": "cid", "redirect_uri": "https://pulse.example.test/api/v1/integrations/ga4/callback",
		"response_type": "code", "access_type": "offline", "prompt": "consent", "state": "state-jwt",
		"scope": ScopeAnalyticsReadonly + " openid email",
	}
	for k, v := range want {
		if q.Get(k) != v {
			t.Errorf("%s = %q, want %q", k, q.Get(k), v)
		}
	}
	// * The secret is never part of a URL a browser sees.
	if strings.Contains(raw, "secret") {
		t.Fatal("the client secret is in the authorization URL")
	}
}

func TestExchangeReturnsTheTokensAndTheGrantedScopes(t *testing.T) {
	f := newFakeGoogle(t)
	f.on("/token", 200, "token_exchange.json")
	before := time.Now()
	tok, err := f.client().Exchange(context.Background(), "4/0Acode", "https://pulse.example.test/cb")
	if err != nil {
		t.Fatal(err)
	}
	if tok.AccessToken != "ya29.a0AfB_synthetic-access-token-exchange" || tok.RefreshToken != "1//09synthetic-refresh-token" {
		t.Fatalf("tokens %+v", tok)
	}
	if !tok.HasScope(ScopeAnalyticsReadonly) || !tok.HasScope("openid") || tok.HasScope("https://www.googleapis.com/auth/webmasters.readonly") {
		t.Fatalf("scopes %v", tok.Scopes)
	}
	if tok.Expiry.Before(before.Add(59*time.Minute)) || tok.Expiry.After(time.Now().Add(61*time.Minute)) {
		t.Fatalf("expiry %v", tok.Expiry)
	}
	req := f.requests()[0]
	if req.form.Get("grant_type") != "authorization_code" || req.form.Get("code") != "4/0Acode" ||
		req.form.Get("redirect_uri") != "https://pulse.example.test/cb" || req.form.Get("client_secret") != "client-secret-value" {
		t.Fatalf("form %v", req.form)
	}
	if req.rawQuery != "" {
		t.Fatalf("the exchange put something in the URL: %q", req.rawQuery)
	}
}

func TestExchangeWithoutARefreshTokenIsReported(t *testing.T) {
	f := newFakeGoogle(t)
	f.on("/token", 200, "token_exchange_no_refresh.json")
	tok, err := f.client().Exchange(context.Background(), "code", "https://pulse.example.test/cb")
	if err != nil {
		t.Fatal(err)
	}
	if tok.RefreshToken != "" {
		t.Fatalf("a refresh token appeared: %q", tok.RefreshToken)
	}
}

// 🔑 invalid_grant is TYPED: a revoked or expired grant can never be retried into working, so callers
// must tell it apart from a blip (the GSC gap: it retries a revoked grant like an outage).
func TestRefreshInvalidGrantIsTyped(t *testing.T) {
	f := newFakeGoogle(t)
	f.on("/token", 400, "invalid_grant.json")
	_, err := f.client().Refresh(context.Background(), "1//dead")
	if !errors.Is(err, ErrInvalidGrant) {
		t.Fatalf("err = %v, want ErrInvalidGrant", err)
	}
	var oe *Error
	if !errors.As(err, &oe) || oe.Status != 400 || oe.Code != "invalid_grant" {
		t.Fatalf("err = %#v", err)
	}
	if strings.Contains(err.Error(), "1//dead") {
		t.Fatal("the refresh token is in the error")
	}
}

func TestOtherOAuthErrorsAreNotInvalidGrant(t *testing.T) {
	f := newFakeGoogle(t)
	f.on("/token", 401, "invalid_client.json")
	_, err := f.client().Refresh(context.Background(), "1//x")
	if err == nil || errors.Is(err, ErrInvalidGrant) {
		t.Fatalf("err = %v", err)
	}
	f.onRaw("/token", 503, []byte("<html>unavailable</html>"))
	_, err = f.client().Refresh(context.Background(), "1//x")
	if err == nil || errors.Is(err, ErrInvalidGrant) {
		t.Fatalf("a 503 = %v", err)
	}
}

func TestRefreshKeepsTheRefreshTokenGoogleDoesNotRepeat(t *testing.T) {
	f := newFakeGoogle(t)
	f.on("/token", 200, "token_refresh.json")
	tok, err := f.client().Refresh(context.Background(), "1//keep")
	if err != nil {
		t.Fatal(err)
	}
	if tok.RefreshToken != "1//keep" || tok.AccessToken != "ya29.a0AfB_synthetic-access-token-refreshed" {
		t.Fatalf("%+v", tok)
	}
	req := f.requests()[0]
	if req.form.Get("grant_type") != "refresh_token" || req.form.Get("refresh_token") != "1//keep" {
		t.Fatalf("form %v", req.form)
	}
}

func TestUserInfoReadsSubAndEmail(t *testing.T) {
	f := newFakeGoogle(t)
	f.on("/v1/userinfo", 200, "userinfo.json")
	info, err := f.client().UserInfo(context.Background(), "ya29.access")
	if err != nil {
		t.Fatal(err)
	}
	if info.Sub != "109876543210987654321" || info.Email != "owner@example.test" || !info.EmailVerified {
		t.Fatalf("%+v", info)
	}
	if got := f.requests()[0].auth; got != "Bearer ya29.access" {
		t.Fatalf("authorization %q", got)
	}
}

func TestUserInfoWithoutASubIsAnError(t *testing.T) {
	f := newFakeGoogle(t)
	f.onRaw("/v1/userinfo", 200, []byte(`{"email":"x@example.test"}`))
	if _, err := f.client().UserInfo(context.Background(), "a"); err == nil {
		t.Fatal("a userinfo answer with no sub was accepted")
	}
}

func TestRevoke(t *testing.T) {
	f := newFakeGoogle(t)
	f.onRaw("/revoke", 200, []byte(`{}`))
	if err := f.client().Revoke(context.Background(), "1//revoke-me"); err != nil {
		t.Fatal(err)
	}
	req := f.requests()[0]
	if req.form.Get("token") != "1//revoke-me" || req.rawQuery != "" {
		t.Fatalf("revoke sent %v / %q", req.form, req.rawQuery)
	}
	// * Already dead is its own error, so the revocation queue can settle it as done.
	f.on("/revoke", 400, "revoke_invalid_token.json")
	if err := f.client().Revoke(context.Background(), "1//gone"); !errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("err = %v, want ErrTokenInvalid", err)
	}
	f.onRaw("/revoke", 500, []byte(`oops`))
	if err := f.client().Revoke(context.Background(), "1//x"); err == nil || errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("a 500 = %v", err)
	}
}

// 🔴 Every body is read through a 32 MiB LimitReader: an answer past it is an error, never an
// unbounded allocation.
func TestReadCappedRefusesABodyPastTheCap(t *testing.T) {
	if _, err := ReadCapped(bytes.NewReader(make([]byte, MaxResponseBytes))); err != nil {
		t.Fatalf("a body exactly at the cap: %v", err)
	}
	_, err := ReadCapped(io.MultiReader(bytes.NewReader(make([]byte, MaxResponseBytes)), strings.NewReader("x")))
	if !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("err = %v, want ErrResponseTooLarge", err)
	}
	// * The bound is on what is READ, not only on what is kept: an endless body stops one byte past it.
	r := &countingReader{}
	if _, err := ReadCapped(r); !errors.Is(err, ErrResponseTooLarge) || r.n > MaxResponseBytes+1+32*1024 {
		t.Fatalf("read %d bytes of an endless body (err %v)", r.n, err)
	}
}

// countingReader is an endless body that counts what was read, and refuses to go far past the cap.
type countingReader struct{ n int }

func (c *countingReader) Read(p []byte) (int, error) {
	if c.n > 2*MaxResponseBytes {
		return 0, errors.New("read far past the cap")
	}
	c.n += len(p)
	return len(p), nil
}

func TestAnOversizedTokenAnswerIsRefused(t *testing.T) {
	f := newFakeGoogle(t)
	f.onRaw("/token", 200, append([]byte(`{"access_token":"`), bytes.Repeat([]byte("a"), MaxResponseBytes+10)...))
	if _, err := f.client().Refresh(context.Background(), "1//x"); !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("err = %v", err)
	}
}

// 🔴 Every call is bounded (the GSC gap: http.DefaultClient with no timeout).
func TestEveryCallHasItsOwnTimeout(t *testing.T) {
	f := newFakeGoogle(t)
	f.stall = 2 * time.Second
	f.on("/token", 200, "token_refresh.json")
	c := f.client()
	c.timeout = 100 * time.Millisecond
	start := time.Now()
	_, err := c.Refresh(context.Background(), "1//x")
	if err == nil || time.Since(start) > time.Second {
		t.Fatalf("err = %v after %v", err, time.Since(start))
	}
	if CallTimeout != 20*time.Second || New("a", "b").timeout != CallTimeout {
		t.Fatalf("the default call timeout is %v", CallTimeout)
	}
}

// 🔴 Logging goes through safelog: nothing this package logs can carry an address or a token.
func TestFailuresAreLoggedScrubbed(t *testing.T) {
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prev) })
	f := newFakeGoogle(t)
	f.onRaw("/revoke", 500, []byte(`{"error":"server_error","error_description":"owner@example.test eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxIn0.sig"}`))
	_ = f.client().Revoke(context.Background(), "1//x")
	if out := buf.String(); strings.Contains(out, "owner@example.test") || strings.Contains(out, "eyJhbGciOiJIUzI1NiJ9") || strings.Contains(out, "1//x") {
		t.Fatalf("unscrubbed log: %s", out)
	}
}
