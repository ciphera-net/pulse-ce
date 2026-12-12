package api

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/eventname"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// defaultSiteTimezone is what a site gets when the client supplies none.
//
// It must be a real IANA name, never "". Every timezone consumer in the codebase
// falls back to UTC on an empty value, so "" and "UTC" behave identically at read
// time — right up until someone forgets the fallback, or until a site's stored
// value CHANGES between "" and a real zone. daily_stats rows are bucketed by the
// timezone in force when they were written and are never recomputed, so that
// transition silently re-buckets every historical row for the site. Storing the
// default explicitly removes the sentinel and the class of bug with it.
const defaultSiteTimezone = "UTC"

// * Validation constants for request inputs (lengths and bounds)
const (
	MaxDomainLen          = 253
	MaxPathLen            = 2048
	MaxReferrerLen        = 2048
	MaxSessionIDLen       = 64
	MaxSiteNameLen        = database.MaxSiteNameLen
	MaxTimezoneLen        = 64
	MaxExcludedPathLen    = 2048
	MaxExcludedPaths      = 50
	MaxEventIDLen         = 64
	MaxEventNameLen       = eventname.MaxLen
	MaxSharePasswordLen   = 512
	MaxCaptchaIDLen       = 128
	MaxCaptchaSolutionLen = 64
	MaxCaptchaTokenLen    = 512
	MaxURLLen             = 4096
	MaxTitleLen           = 512
	MaxPlanIDLen          = 32
	MaxIntervalLen        = 16
	ScreenDimensionMin    = 0
	ScreenDimensionMax    = 99999
	LimitMin              = 1
	LimitMaxPages         = 1000
	LimitMaxStats         = 100
	LimitMaxAudit         = 100
	PageviewLimitMin      = 1
	PageviewLimitMax      = 10000000

	// Billing input caps (checkout + settings). Bounds chosen to comfortably fit
	// real business/address/VAT values while rejecting abusive payloads (P2-23).
	MaxBusinessNameLen = 200
	MaxAddressLen      = 200
	MaxCityLen         = 100
	MaxPostalCodeLen   = 20
	MaxVatIDLen        = 24
)

// * Allowed values for enum-like query/body fields
var (
	AllowedStatsInterval = []string{"day", "hour", "minute"}
	// AllowedBillingPlanID is EVERY plan id the product knows, not the self-serve
	// menu — it gates the admin GRANT handler as well as checkout, and the two
	// want different sets. Membership here does not make a plan purchasable:
	// every checkout/change-plan path immediately calls GetPriceCentsOK and 400s
	// an unpriced combination, so an unpriced id is refused a line later
	// ("no price found…") instead of at the allowlist. "free" has always been in
	// this list with no priceCatalog entry, which is the same shape.
	//
	// The grant-only tiers must therefore be listed, or GrantPlanHandler rejects
	// them. "pioneer" was NOT listed for that reason from 27-04-2026 until now,
	// so the production pioneer org had to be written by hand-SQL — skipping the
	// handler AND its org_audit_log write. Listing it fixes that historic gap;
	// listing "opensource" (02-09-2026), "startups" (05-09-2026) and "nonprofit" (30-11-2026) avoids
	// repeating it. TestPlansAreGrantable
	// pins the parity so a future tier cannot fall in the same hole.
	AllowedBillingPlanID   = []string{"free", "solo", "team", "business", "pioneer", "opensource", "startups", "nonprofit"}
	AllowedBillingInterval = []string{"month", "year"}
	AllowedCollectGeoData  = []string{"full", "country", "none"}
)

// BadRequest writes a 400 response with a consistent error body and returns true so caller can return.
func BadRequest(c *gin.Context, message string) {
	// * The public API promises ONE error shape. Handlers are shared with the
	// * dashboard, whose frontend already parses the flat {"error": "..."} form, so
	// * the shape is selected by the caller's auth mode rather than by changing it
	// * everywhere: an API-key caller gets the documented envelope, a session
	// * caller gets exactly what it got before. Every machine principal (an API
	// * key, or an MCP grant from M3) gets the envelope — isMachineAuthMode is
	// * the one list of them.
	// *
	// * Without this a client parsing error.code worked for 401/404 (emitted by the
	// * key middleware) and broke on every 400 (emitted here) — the kind of
	// * inconsistency that is free to fix now and a breaking change later.
	if mode, _ := c.Get(ctxAuthMode); isMachineAuthMode(mode) {
		c.JSON(http.StatusBadRequest, gin.H{
			"error": gin.H{
				"type":    "invalid_request",
				"code":    "invalid_request",
				"message": message,
			},
		})
		return
	}
	c.JSON(http.StatusBadRequest, gin.H{"error": message})
}

// RequireParam returns the URL param value; if empty, writes 400 and returns "", false.
func RequireParam(c *gin.Context, name string) (string, bool) {
	v := strings.TrimSpace(c.Param(name))
	if v == "" {
		BadRequest(c, "missing required path parameter: "+name)
		return "", false
	}
	return v, true
}

// RequireUUIDParam returns the URL param value if it is a valid UUID; otherwise writes 400 and returns "", false.
func RequireUUIDParam(c *gin.Context, name string) (string, bool) {
	v := strings.TrimSpace(c.Param(name))
	if v == "" {
		BadRequest(c, "missing required path parameter: "+name)
		return "", false
	}
	if _, err := uuid.Parse(v); err != nil {
		BadRequest(c, "invalid path parameter: "+name+" must be a valid UUID")
		return "", false
	}
	return v, true
}

// ParseLimit parses query parameter name as int; if missing or invalid, uses default.
// If value is present but outside [min, max], writes 400 and returns 0, false.
func ParseLimit(c *gin.Context, name string, defaultVal, min, max int) (int, bool) {
	s := c.DefaultQuery(name, strconv.Itoa(defaultVal))
	n, err := strconv.Atoi(s)
	if err != nil {
		BadRequest(c, name+" must be an integer between "+strconv.Itoa(min)+" and "+strconv.Itoa(max))
		return 0, false
	}
	if n < min || n > max {
		BadRequest(c, name+" must be between "+strconv.Itoa(min)+" and "+strconv.Itoa(max))
		return 0, false
	}
	return n, true
}

// AllowlistQuery returns the query param value if it is in allowed; otherwise writes 400 and returns "", false.
// If the param is missing, returns defaultVal and true.
func AllowlistQuery(c *gin.Context, name string, defaultVal string, allowed []string) (string, bool) {
	s := c.DefaultQuery(name, defaultVal)
	for _, a := range allowed {
		if s == a {
			return s, true
		}
	}
	BadRequest(c, name+" must be one of: "+strings.Join(allowed, ", "))
	return "", false
}

// AllowlistString returns value if it is in allowed; otherwise returns false and a message for BadRequest.
func AllowlistString(value string, fieldName string, allowed []string) (string, bool) {
	for _, a := range allowed {
		if value == a {
			return value, true
		}
	}
	return "", false
}

// MaxLength checks s length; if over max, returns an error message for BadRequest.
func MaxLength(s string, max int, fieldName string) string {
	if len(s) > max {
		return fieldName + " must be at most " + strconv.Itoa(max) + " characters"
	}
	return ""
}

// IntInRange checks n is in [min, max]; if not, returns an error message for BadRequest.
func IntInRange(n int, min, max int, fieldName string) string {
	if n < min || n > max {
		return fieldName + " must be between " + strconv.Itoa(min) + " and " + strconv.Itoa(max)
	}
	return ""
}

// Float64InRange checks f is in [min, max]; if not, returns an error message for BadRequest.
func Float64InRange(f float64, min, max float64, fieldName string) string {
	if f < min || f > max {
		return fieldName + " must be between " + strconv.FormatFloat(min, 'f', -1, 64) + " and " + strconv.FormatFloat(max, 'f', -1, 64)
	}
	return ""
}

// QueryParamMaxLength checks query param name length; if over max, writes 400 and returns false.
func QueryParamMaxLength(c *gin.Context, name string, max int) bool {
	v := c.Query(name)
	if len(v) > max {
		BadRequest(c, name+" must be at most "+strconv.Itoa(max)+" characters")
		return false
	}
	return true
}

// * EventNameRegex allows only alphanumeric and underscore (privacy-safe, no PII). The one
// * definition is internal/eventname's, shared with the analytics import (PULSE-120).
var EventNameRegex = eventname.Pattern

// EventNameValid validates event name: non-empty, length <= MaxEventNameLen, alphanumeric + underscore only.
// Returns an error message for BadRequest, or "" if valid. Empty is valid: the handler reads it as "pageview".
func EventNameValid(s string) string {
	return eventname.Valid(s)
}
