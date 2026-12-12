package apierror

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"

	"github.com/gin-gonic/gin"
)

// serve runs one request through RequestIDMiddleware and a handler that aborts with err, the way the API's
// rate-limit middlewares do, and returns the response.
func serve(t *testing.T, requestID string, abort func(c *gin.Context)) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(RequestIDMiddleware())
	r.GET("/x", abort)
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	if requestID != "" {
		req.Header.Set(RequestIDHeader, requestID)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// TestRateLimitWireShape pins the bytes the dashboard and API clients read.
func TestRateLimitWireShape(t *testing.T) {
	w := serve(t, "REQTEST_ABC123", func(c *gin.Context) {
		RateLimitExceeded(30).WithDetails(map[string]interface{}{"tier": "general", "limit": 10}).Abort(c)
	})
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", w.Code)
	}
	if got := w.Header().Get(RequestIDHeader); got != "REQTEST_ABC123" {
		t.Errorf("X-Request-ID = %q, want the caller's id echoed", got)
	}
	want := `{"error":{"code":"RATE_LIMIT_EXCEEDED","message":"Rate limit exceeded. Please try again later.",` +
		`"details":{"limit":10,"tier":"general"},"request_id":"REQTEST_ABC123"}}`
	if got := w.Body.String(); got != want {
		t.Errorf("body =\n%s\nwant\n%s", got, want)
	}
}

// TestRateLimitWithoutRetryAfterHasNoDetails: a zero wait leaves details out of the JSON altogether.
func TestRateLimitWithoutRetryAfterHasNoDetails(t *testing.T) {
	w := serve(t, "REQTEST_ABC123", func(c *gin.Context) { RateLimitExceeded(0).Abort(c) })
	want := `{"error":{"code":"RATE_LIMIT_EXCEEDED","message":"Rate limit exceeded. Please try again later.",` +
		`"request_id":"REQTEST_ABC123"}}`
	if got := w.Body.String(); got != want {
		t.Errorf("body =\n%s\nwant\n%s", got, want)
	}
}

// TestGeneratedRequestIDFormat: with no X-Request-ID from the caller, the id is REQ<base36>_<6 base36>, upper case,
// and the same id is echoed in the header and stored for handlers.
func TestGeneratedRequestIDFormat(t *testing.T) {
	var stored string
	w := serve(t, "", func(c *gin.Context) {
		stored = GetRequestID(c)
		c.Status(http.StatusNoContent)
	})
	got := w.Header().Get(RequestIDHeader)
	if !regexp.MustCompile(`^REQ[0-9A-Z]+_[0-9A-Z]{6}$`).MatchString(got) {
		t.Errorf("generated id %q does not match REQ<base36>_<6 base36>", got)
	}
	if stored != got {
		t.Errorf("GetRequestID = %q, header = %q: they must be the same id", stored, got)
	}
}

func TestGetRequestIDWithoutMiddleware(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	if got := GetRequestID(c); got != "" {
		t.Errorf("GetRequestID without the middleware = %q, want empty", got)
	}
}
