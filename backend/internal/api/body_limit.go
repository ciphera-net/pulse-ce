package api

import (
	"net/http"

	"github.com/gin-gonic/gin"
)

// MaxRequestBody is the global cap on every request body: 1 MiB, against memory exhaustion. A
// handler may tighten it with its own http.MaxBytesReader, never loosen it — the outer reader is hit
// first. The analytics-import batches are sized to fit it rather than loosening it for one route
// (design §3.12b M2-e).
const MaxRequestBody = 1 << 20

// BodyLimitMiddleware wraps every request body in an http.MaxBytesReader of MaxRequestBody. A read
// past it returns *http.MaxBytesError, which a handler may answer 413.
func BodyLimitMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, MaxRequestBody)
		c.Next()
	}
}
