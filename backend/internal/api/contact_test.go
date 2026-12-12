//go:build !community

package api

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/captcha/pkg/client"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/relay"
	"github.com/gin-gonic/gin"
)

// * contactTestEnv wires the handler with stub captcha + relay HTTP servers so
// * tests assert the REAL outbound payloads, not just status codes.
type contactTestEnv struct {
	router       *gin.Engine
	relayCalls   *[]map[string]interface{}
	captchaValid bool
}

func newContactTestEnv(t *testing.T, captchaValid bool, riskScore int) *contactTestEnv {
	t.Helper()
	gin.SetMode(gin.TestMode)

	relayCalls := &[]map[string]interface{}{}
	relaySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]interface{}
		_ = json.NewDecoder(r.Body).Decode(&payload)
		*relayCalls = append(*relayCalls, payload)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(relaySrv.Close)

	captchaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !captchaValid {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"valid": true, "risk_score": riskScore,
		})
	}))
	t.Cleanup(captchaSrv.Close)

	cfg := &config.Config{ContactRecipient: "hello@ciphera.net"}
	relayClient := relay.New(relaySrv.URL, "test-key", nil)
	captchaClient := client.New(captchaSrv.URL)

	r := gin.New()
	r.POST("/api/contact", ContactHandler(relayClient, cfg, captchaClient))
	return &contactTestEnv{router: r, relayCalls: relayCalls, captchaValid: captchaValid}
}

func (e *contactTestEnv) post(t *testing.T, body map[string]interface{}) *httptest.ResponseRecorder {
	t.Helper()
	buf, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/api/contact", bytes.NewReader(buf))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	e.router.ServeHTTP(w, req)
	return w
}

func validContactBody() map[string]interface{} {
	return map[string]interface{}{
		"name":           "Ada Lovelace",
		"email":          "ada@example.com",
		"company":        "Analytical Engines BV",
		"topic":          "Sales & Enterprise",
		"message":        "We would like a custom plan for about 20 sites.",
		"captcha_token":  "tok",
		"page_loaded_at": time.Now().UnixMilli() - 5000,
	}
}

func TestContactHandlerSendsViaRelayWithReplyTo(t *testing.T) {
	env := newContactTestEnv(t, true, 90)
	w := env.post(t, validContactBody())

	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d (%s)", w.Code, w.Body.String())
	}
	if len(*env.relayCalls) != 1 {
		t.Fatalf("expected exactly 1 relay send, got %d", len(*env.relayCalls))
	}
	call := (*env.relayCalls)[0]
	if call["email"] != "hello@ciphera.net" {
		t.Errorf("recipient = %v, want hello@ciphera.net", call["email"])
	}
	if call["reply_to"] != "ada@example.com" {
		t.Errorf("reply_to = %v, want submitter address", call["reply_to"])
	}
	// The submission travels as TEMPLATE DATA since the all-mail change
	// (02-09-2026): iris's pulse_contact shell template owns subject and
	// layout, and html-escapes every value. The wire pin moves with it.
	if call["template"] != "pulse_contact" {
		t.Errorf("template = %v, want pulse_contact", call["template"])
	}
	data, _ := call["data"].(map[string]interface{})
	if data == nil {
		t.Fatalf("send carried no data map: %v", call)
	}
	for key, want := range map[string]string{
		"name":    "Ada Lovelace",
		"email":   "ada@example.com",
		"company": "Analytical Engines BV",
		"topic":   "Sales & Enterprise",
	} {
		if data[key] != want {
			t.Errorf("data[%q] = %v, want %q", key, data[key], want)
		}
	}
	if msg, _ := data["message"].(string); !bytes.Contains([]byte(msg), []byte("custom plan")) {
		t.Errorf("data[message] missing the submission text: %q", msg)
	}
}

func TestContactHandlerHoneypotDropsSilently(t *testing.T) {
	env := newContactTestEnv(t, true, 90)
	body := validContactBody()
	body["website"] = "https://spam.example"
	w := env.post(t, body)

	// * Bots must see success — but nothing may be sent.
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200 for honeypot, got %d", w.Code)
	}
	if len(*env.relayCalls) != 0 {
		t.Fatalf("honeypot submission must not reach relay, got %d sends", len(*env.relayCalls))
	}
}

func TestContactHandlerRejectsTooFastSubmission(t *testing.T) {
	env := newContactTestEnv(t, true, 90)
	body := validContactBody()
	body["page_loaded_at"] = time.Now().UnixMilli() - 500 // 0.5s dwell
	w := env.post(t, body)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for sub-2s dwell, got %d", w.Code)
	}
	if len(*env.relayCalls) != 0 {
		t.Fatal("fast submission must not reach relay")
	}
}

func TestContactHandlerValidation(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(map[string]interface{})
	}{
		{"bad email", func(m map[string]interface{}) { m["email"] = "not-an-email" }},
		{"unknown topic", func(m map[string]interface{}) { m["topic"] = "Partnership" }},
		{"short message", func(m map[string]interface{}) { m["message"] = "hi" }},
		{"short name", func(m map[string]interface{}) { m["name"] = "A" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newContactTestEnv(t, true, 90)
			body := validContactBody()
			tc.mutate(body)
			w := env.post(t, body)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("expected 400, got %d", w.Code)
			}
			if len(*env.relayCalls) != 0 {
				t.Fatal("invalid submission must not reach relay")
			}
		})
	}
}

func TestContactHandlerRequiresCaptcha(t *testing.T) {
	env := newContactTestEnv(t, true, 90)
	body := validContactBody()
	delete(body, "captcha_token")
	w := env.post(t, body)

	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when captcha missing, got %d", w.Code)
	}
	var resp map[string]interface{}
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp["require_captcha"] != true {
		t.Errorf("expected require_captcha flag, got %v", resp)
	}
}

func TestContactHandlerRejectsInvalidCaptcha(t *testing.T) {
	env := newContactTestEnv(t, false, 0)
	w := env.post(t, validContactBody())

	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for invalid captcha, got %d", w.Code)
	}
	if len(*env.relayCalls) != 0 {
		t.Fatal("invalid captcha must not reach relay")
	}
}

func TestContactHandlerRejectsLowRiskScore(t *testing.T) {
	env := newContactTestEnv(t, true, 10)
	w := env.post(t, validContactBody())

	if w.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for low risk score, got %d", w.Code)
	}
	if len(*env.relayCalls) != 0 {
		t.Fatal("low-risk-score captcha must not reach relay")
	}
}

// * Rejection log lines must never carry the client address: every reject path
// * logs a short keyed digest (ip_digest) and no raw ip= attribute.
func TestContactHandlerRejectionLogsCarryNoIP(t *testing.T) {
	// * httptest requests arrive from this address.
	const testIP = "192.0.2.1"

	cases := []struct {
		name        string
		captchaOK   bool
		risk        int
		mutate      func(map[string]interface{})
		wantMessage string
	}{
		{"honeypot", true, 90, func(b map[string]interface{}) { b["website"] = "https://spam.example" }, "contact honeypot tripped"},
		{"too fast", true, 90, func(b map[string]interface{}) { b["page_loaded_at"] = time.Now().UnixMilli() }, "implausible dwell time"},
		{"invalid captcha", false, 0, func(map[string]interface{}) {}, "captcha token validation failed"},
		{"low risk score", true, 10, func(map[string]interface{}) {}, "risk score too low"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(prev) })

			env := newContactTestEnv(t, tc.captchaOK, tc.risk)
			body := validContactBody()
			tc.mutate(body)
			env.post(t, body)

			out := logs.String()
			if !strings.Contains(out, tc.wantMessage) {
				t.Fatalf("expected a %q log line, got %q", tc.wantMessage, out)
			}
			if strings.Contains(out, testIP) {
				t.Errorf("rejection log carries the raw client IP: %q", out)
			}
			if strings.Contains(out, " ip=") {
				t.Errorf("rejection log carries an ip attribute: %q", out)
			}
			if !strings.Contains(out, "ip_digest=") {
				t.Errorf("rejection log carries no ip_digest: %q", out)
			}
		})
	}
}
