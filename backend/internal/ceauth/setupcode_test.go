//go:build community

package ceauth

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

// noDatabase is a database that is never there: a handler that reaches it panics, and the test with it.
func noDatabase() *sql.DB { return nil }

const testSetupCode = "0123456789abcdef0123456789abcdef"

// The setup code an install sets is the one that matches, whole and exactly; without one the service makes its own,
// in setup.sh's form, new for each start.
func TestCommunitySetupCodeMatches(t *testing.T) {
	s := New(noDatabase, nil, strings.Repeat("j", 48), "https://analytics.example.com", nil,
		Options{AppURL: "https://analytics.example.com", SetupCode: testSetupCode})
	if s.setupCodeMade {
		t.Error("a code the install set is reported as made at this start")
	}
	for given, want := range map[string]bool{
		testSetupCode:                      true,
		"":                                 false,
		testSetupCode[:31]:                 false,
		testSetupCode + "0":                false,
		strings.ToUpper(testSetupCode):     false,
		"0123456789abcdef0123456789abcdee": false,
	} {
		if got := s.SetupCodeMatches(given); got != want {
			t.Errorf("SetupCodeMatches(%q) = %v, want %v", given, got, want)
		}
	}
	if got, want := s.SetupAddress(), "https://analytics.example.com/login?code="+testSetupCode; got != want {
		t.Errorf("SetupAddress() = %q, want %q (the first run's own address, as setup.sh prints it)", got, want)
	}

	made := New(noDatabase, nil, strings.Repeat("j", 48), "https://analytics.example.com", nil, Options{})
	other := New(noDatabase, nil, strings.Repeat("j", 48), "https://analytics.example.com", nil, Options{})
	if !made.setupCodeMade || !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(made.setupCode) {
		t.Fatalf("made code %q (made %v); want 32 hex characters made at this start", made.setupCode, made.setupCodeMade)
	}
	if made.setupCode == other.setupCode {
		t.Error("two starts made the same setup code")
	}
	if made.SetupCodeMatches("") || !made.SetupCodeMatches(made.setupCode) {
		t.Error("a made code must match itself and never the empty string")
	}
}

// The first account's call is refused without the right code before the request is read and before any database
// read (the database here panics if reached), with the first run's own sentence, so the answer tells a caller without
// the code nothing about the server or the fields it sent.
func TestCommunitySetupRefusesWithoutTheCode(t *testing.T) {
	gin.SetMode(gin.TestMode)
	s := New(noDatabase, nil, strings.Repeat("j", 48), "https://analytics.example.com", nil,
		Options{AppURL: "https://analytics.example.com", SetupCode: testSetupCode})
	r := gin.New()
	s.Mount(r.Group("/api/v1/auth"))
	for name, header := range map[string]string{"no code": "", "a wrong code": "fedcba9876543210fedcba9876543210",
		"the code in capitals": strings.ToUpper(testSetupCode)} {
		t.Run(name, func(t *testing.T) {
			w := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/setup",
				strings.NewReader(`{"name":"A","email":"not an address","password":"short"}`))
			req.Header.Set("Content-Type", "application/json")
			if header != "" {
				req.Header.Set(SetupCodeHeader, header)
			}
			r.ServeHTTP(w, req)
			var got struct{ Code, Error string }
			_ = json.Unmarshal(w.Body.Bytes(), &got)
			if w.Code != http.StatusForbidden || got.Code != "setup_code" || got.Error != SetupCodeRefused {
				t.Fatalf("POST /setup: %d %s; want 403, code setup_code and the first run's sentence", w.Code, w.Body)
			}
		})
	}
	// * With the right code the same request goes on to its own checks: the bad address is refused, still with no
	// * database read.
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/setup",
		strings.NewReader(`{"name":"A","email":"not an address","password":"a long enough password"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(SetupCodeHeader, testSetupCode)
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), `"invalid_email"`) {
		t.Fatalf("POST /setup with the code: %d %s; want the address refused (400 invalid_email)", w.Code, w.Body)
	}
}

// The refusal is the sentence ruled for the first run, word for word.
func TestCommunitySetupCodeRefusalWording(t *testing.T) {
	const ruled = "To create the first account, open the address setup.sh printed. It is also in the server's log."
	if SetupCodeRefused != ruled {
		t.Fatalf("SetupCodeRefused = %q, want the ruled sentence %q", SetupCodeRefused, ruled)
	}
}
