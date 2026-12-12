//go:build !community

package apierror

import (
	"net/http"
	"net/http/httptest"
	"testing"

	captchaerrors "github.com/ciphera/captcha/pkg/errors"
	"github.com/gin-gonic/gin"
)

// TestSameBytesAsTheCaptchaPackage proves the move changed nothing on the wire: the same request through the captcha
// package's middleware and error, and through this package's, gives the same status, header and body. It runs in the
// Cloud build only, because the Community Edition is built without the captcha module.
func TestSameBytesAsTheCaptchaPackage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	run := func(mw gin.HandlerFunc, abort func(c *gin.Context)) *httptest.ResponseRecorder {
		r := gin.New()
		r.Use(mw)
		r.GET("/x", abort)
		req := httptest.NewRequest(http.MethodGet, "/x", nil)
		req.Header.Set(RequestIDHeader, "REQSAME_ABC123")
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w
	}
	details := map[string]interface{}{"tier": "strict", "limit": 3}
	for _, retryAfter := range []int{0, 1, 60} {
		ours := run(RequestIDMiddleware(), func(c *gin.Context) {
			RateLimitExceeded(retryAfter).WithDetails(details).Abort(c)
		})
		theirs := run(captchaerrors.RequestIDMiddleware(), func(c *gin.Context) {
			captchaerrors.RateLimitExceeded(retryAfter).WithDetails(details).Abort(c)
		})
		if ours.Code != theirs.Code || ours.Body.String() != theirs.Body.String() ||
			ours.Header().Get(RequestIDHeader) != theirs.Header().Get(RequestIDHeader) {
			t.Errorf("retryAfter=%d: ours %d %q %s, captcha %d %q %s", retryAfter,
				ours.Code, ours.Header().Get(RequestIDHeader), ours.Body.String(),
				theirs.Code, theirs.Header().Get(RequestIDHeader), theirs.Body.String())
		}
		plainOurs := run(RequestIDMiddleware(), func(c *gin.Context) { RateLimitExceeded(retryAfter).Abort(c) })
		plainTheirs := run(captchaerrors.RequestIDMiddleware(), func(c *gin.Context) {
			captchaerrors.RateLimitExceeded(retryAfter).Abort(c)
		})
		if plainOurs.Body.String() != plainTheirs.Body.String() {
			t.Errorf("retryAfter=%d without details: ours %s, captcha %s", retryAfter, plainOurs.Body.String(), plainTheirs.Body.String())
		}
	}
}
