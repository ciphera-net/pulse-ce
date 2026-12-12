package apierror

import (
	"math/rand"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
)

// RequestIDHeader is the header that carries the request id both ways.
const RequestIDHeader = "X-Request-ID"

// requestIDKey is the gin context key the id is stored under.
const requestIDKey = "request_id"

// RequestIDMiddleware gives every request an id: the caller's X-Request-ID when it sent one, else a new
// REQ<base36 milliseconds>_<6 base36 characters> (the format the dashboard uses), and echoes it in the response.
func RequestIDMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		requestID := c.GetHeader(RequestIDHeader)
		if requestID == "" {
			timestamp := strconv.FormatInt(time.Now().UnixMilli(), 36)
			random := strconv.FormatInt(rand.Int63(), 36)[:6]
			requestID = "REQ" + strings.ToUpper(timestamp) + "_" + strings.ToUpper(random)
		}
		c.Set(requestIDKey, requestID)
		c.Header(RequestIDHeader, requestID)
		c.Next()
	}
}

// GetRequestID returns the request's id, or "" when the middleware did not run.
func GetRequestID(c *gin.Context) string {
	if id, exists := c.Get(requestIDKey); exists {
		if str, ok := id.(string); ok {
			return str
		}
	}
	return ""
}
