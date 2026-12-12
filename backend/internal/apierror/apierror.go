// Package apierror is the JSON error shape and the request-id middleware the API uses: the parts of the captcha
// module's pkg/errors that pulse-backend called (RateLimitExceeded, RequestIDMiddleware, GetRequestID), moved here so
// that pulse-backend no longer needs the private captcha module to build (Community Edition plan, Phase 1).
//
// 🔴 THE WIRE SHAPE IS UNCHANGED: {"error":{"code","message","details","request_id"}}, the X-Request-ID header, the
// REQ<base36 time>_<base36 random> id format and the "request_id" context key are byte-for-byte what the captcha
// package produced, because the dashboard and API clients read them. apierror_test.go pins them.
package apierror

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// ErrorCode is the machine-readable code of an API error.
type ErrorCode string

// ErrCodeRateLimitExceeded is the code of a 429.
const ErrCodeRateLimitExceeded ErrorCode = "RATE_LIMIT_EXCEEDED"

// APIError is one API error response.
type APIError struct {
	Code       ErrorCode   `json:"code"`
	Message    string      `json:"message"`
	Details    interface{} `json:"details,omitempty"`
	RequestID  string      `json:"request_id"`
	StatusCode int         `json:"-"` // the HTTP status; not serialised
}

// ErrorResponse wraps an APIError the way every response carries it.
type ErrorResponse struct {
	Error APIError `json:"error"`
}

// New returns an APIError with a fresh request id; Abort replaces it with the request's own id when there is one.
func New(code ErrorCode, message string, statusCode int) *APIError {
	return &APIError{
		Code:       code,
		Message:    message,
		StatusCode: statusCode,
		RequestID:  uuid.New().String(),
	}
}

// WithDetails sets the error's details.
func (e *APIError) WithDetails(details interface{}) *APIError {
	e.Details = details
	return e
}

// WithRequestID sets the error's request id.
func (e *APIError) WithRequestID(requestID string) *APIError {
	e.RequestID = requestID
	return e
}

// Error implements the error interface.
func (e *APIError) Error() string {
	return e.Message
}

// Send writes the error as the JSON response.
func (e *APIError) Send(c *gin.Context) {
	c.JSON(e.StatusCode, ErrorResponse{Error: *e})
}

// Abort writes the error and stops the handler chain, carrying the request's own id when the middleware set one.
func (e *APIError) Abort(c *gin.Context) {
	if requestID := GetRequestID(c); requestID != "" {
		e.RequestID = requestID
	}
	c.AbortWithStatusJSON(e.StatusCode, ErrorResponse{Error: *e})
}

// RateLimitExceeded is a 429 with the seconds to wait, when known.
func RateLimitExceeded(retryAfter int) *APIError {
	err := New(ErrCodeRateLimitExceeded, "Rate limit exceeded. Please try again later.", http.StatusTooManyRequests)
	if retryAfter > 0 {
		err.WithDetails(map[string]int{"retry_after_seconds": retryAfter})
	}
	return err
}
