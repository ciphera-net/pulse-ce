package api

import (
	"bytes"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

// * Google's OAuth redirects bring a one-time authorization code and a signed state in the query;
// * the request log keeps the parameter names and never their values.
func TestRequestLoggerRedactsGoogleCallbacks(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var buf bytes.Buffer
	prev, flags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	defer func() { log.SetOutput(prev); log.SetFlags(flags) }()

	r := gin.New()
	r.Use(RequestLoggerMiddleware())
	for _, p := range []string{"/api/v1/integrations/ga4/callback", "/api/v1/integrations/gsc/callback"} {
		r.GET(p, func(c *gin.Context) { c.Status(http.StatusFound) })
		buf.Reset()
		r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, p+"?state=SECRETSTATE&code=4/SECRETCODE&scope=email", nil))
		line := buf.String()
		if strings.Contains(line, "SECRETCODE") || strings.Contains(line, "SECRETSTATE") || !strings.Contains(line, "code=") {
			t.Errorf("%s logged %q", p, line)
		}
	}
	// * A control: a path outside the list keeps its query as before.
	r.GET("/api/v1/sites", func(c *gin.Context) { c.Status(http.StatusOK) })
	buf.Reset()
	r.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/v1/sites?page=2", nil))
	if !strings.Contains(buf.String(), "page=2") {
		t.Errorf("control logged %q", buf.String())
	}
}
