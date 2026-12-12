//go:build community

package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/ceauth"
	"github.com/gin-gonic/gin"
)

const fakeSetupCode = "0123456789abcdef0123456789abcdef"

type fakeSetup struct {
	open  bool
	err   error
	reads int
}

func (f *fakeSetup) SetupOpen(context.Context) (bool, error) {
	f.reads++
	return f.open, f.err
}

func (f *fakeSetup) SetupCodeMatches(code string) bool { return code == fakeSetupCode }

// The public site look-up answers during the first run only (review F6), and only with the setup code (review F1):
// through the limiter to the handler while the server has no account and the request carries the code, 403 before
// either without it, 404 without the limiter once the server has an account (whatever code is sent), remembered so
// later requests read nothing, and 503 when the count cannot be read.
func TestCommunitySiteLookupOnlyDuringTheFirstRun(t *testing.T) {
	gin.SetMode(gin.TestMode)
	limited, handled := 0, 0
	limit := func(c *gin.Context) { limited++; c.Next() }
	state := &fakeSetup{open: true}
	r := gin.New()
	r.POST("/api/tools/site-lookup", guardToFirstRun(state, limit), func(c *gin.Context) { handled++; c.Status(http.StatusOK) })
	callWith := func(code string) (int, string) {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/tools/site-lookup", nil)
		if code != "" {
			req.Header.Set(ceauth.SetupCodeHeader, code)
		}
		r.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}
	call := func() int { code, _ := callWith(fakeSetupCode); return code }

	for _, code := range []string{"", "fedcba9876543210fedcba9876543210"} {
		status, body := callWith(code)
		if status != http.StatusForbidden || !strings.Contains(body, `"setup_code"`) || limited != 0 || handled != 0 {
			t.Fatalf("no account yet, code %q: %d %s, limiter %d, handler %d; want 403 setup_code before both", code,
				status, body, limited, handled)
		}
	}
	if code := call(); code != http.StatusOK || limited != 1 || handled != 1 {
		t.Fatalf("no account yet, with the code: %d, limiter %d, handler %d; want 200 through both", code, limited, handled)
	}
	state.open = false
	if code := call(); code != http.StatusNotFound || limited != 1 || handled != 1 {
		t.Fatalf("after the first account: %d, limiter %d, handler %d; want 404 before either", code, limited, handled)
	}
	if code, _ := callWith(""); code != http.StatusNotFound {
		t.Fatalf("after the first account, no code: %d; want 404, as a route that was never mounted", code)
	}
	reads := state.reads
	state.open = true // * even if the count said otherwise now, the closed answer holds without a read
	if code := call(); code != http.StatusNotFound || state.reads != reads {
		t.Fatalf("closed again: %d after %d more reads; want 404 with none", code, state.reads-reads)
	}

	failing := &fakeSetup{err: errors.New("database down")}
	r2 := gin.New()
	r2.POST("/x", guardToFirstRun(failing, limit), func(c *gin.Context) { handled++; c.Status(http.StatusOK) })
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/x", nil)
	req.Header.Set(ceauth.SetupCodeHeader, fakeSetupCode)
	r2.ServeHTTP(w, req)
	if w.Code != http.StatusServiceUnavailable || handled != 1 {
		t.Fatalf("count unreadable: %d, handler %d; want 503 and no handler", w.Code, handled)
	}
}
