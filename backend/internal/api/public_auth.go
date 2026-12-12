package api

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/ciphera/pulse-backend/internal/apierror"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/gin-gonic/gin"
	"github.com/golang-jwt/jwt/v5"
	"github.com/redis/go-redis/v9"
	"golang.org/x/crypto/bcrypt"
)

const (
	shareSessionCookieName = "pulse_share_session"
	shareSessionDuration   = 1 * time.Hour
)

type PublicAuthRequest struct {
	Password        string `json:"password" binding:"required"`
	CaptchaToken    string `json:"captcha_token"`
	CaptchaID       string `json:"captcha_id"`
	CaptchaSolution string `json:"captcha_solution"`
}

// ShareChallenge checks the human challenge a share-link password attempt carries. Cloud asks Ciphera's captcha
// service (NewCaptchaShareChallenge, public_auth_captcha.go). The Community Edition has no captcha service, so it
// passes nil and each address gets sharePasswordAttempts tries per site per sharePasswordWindow instead, on top of
// the public group's own limit.
type ShareChallenge interface {
	Passed(req PublicAuthRequest) bool
}

const (
	sharePasswordAttempts = 10
	sharePasswordWindow   = 15 * time.Minute
)

// * PublicSiteAuthHandler authenticates a user for a password-protected public dashboard.
// * On success, sets an HttpOnly cookie with a signed JWT so subsequent requests don't need password/captcha.
// * challenge nil (the Community Edition) puts the per-site attempt limit in the captcha's place; rdb holds its
// * counters (nil: the in-process fallback counts).
func PublicSiteAuthHandler(db *database.Client, challenge ShareChallenge, rdb *redis.Client, cfg *config.Config) gin.HandlerFunc {
	return func(c *gin.Context) {
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}

		var req PublicAuthRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			BadRequest(c, "Invalid request body")
			return
		}

		if len(req.Password) > MaxSharePasswordLen {
			BadRequest(c, "password too long")
			return
		}

		// * Get site
		site, err := db.GetSiteByID(c.Request.Context(), siteID)
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to get site"})
			return
		}
		if site == nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "Site not found"})
			return
		}
		if !site.IsPublic {
			c.JSON(http.StatusForbidden, gin.H{"error": "Site is private"})
			return
		}
		if !site.PasswordHash.Valid || site.PasswordHash.String == "" {
			c.JSON(http.StatusBadRequest, gin.H{"error": "Site is not password-protected"})
			return
		}

		// * Verify the challenge first (prevents brute-force). Without one, the
		// * per-site attempt limit takes its place.
		if challenge != nil {
			if !challenge.Passed(req) {
				c.JSON(http.StatusUnauthorized, gin.H{"error": "Captcha required", "is_protected": true})
				return
			}
		} else if !sharePasswordAttemptAllowed(c, rdb, siteID) {
			return
		}

		// * Verify password
		if err := bcrypt.CompareHashAndPassword([]byte(site.PasswordHash.String), []byte(req.Password)); err != nil {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "Invalid password", "is_protected": true})
			return
		}

		// * Issue session JWT. "aud": AudienceShareSession keeps this token from
		// * being usable anywhere a login session or a GSC OAuth state is expected —
		// * see jwt_audience.go. A cookie minted before this change carries no
		// * "aud" and stops validating the moment this deploys; shareSessionDuration
		// * is one hour, so every pre-existing cookie is gone within it regardless.
		now := time.Now()
		token := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
			"site_id": siteID,
			"type":    "share_session",
			"aud":     AudienceShareSession,
			"iat":     now.Unix(),
			"exp":     now.Add(shareSessionDuration).Unix(),
		})
		tokenString, err := token.SignedString([]byte(cfg.LocalSecret))
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to create session"})
			return
		}

		// * Set HttpOnly cookie scoped to this site's public API path
		isSecure := cfg.Env != "development"
		c.SetSameSite(http.SameSiteStrictMode)
		c.SetCookie(
			shareSessionCookieName,
			tokenString,
			int(shareSessionDuration.Seconds()),
			fmt.Sprintf("/api/v1/public/sites/%s", siteID),
			"", // domain — let browser default
			isSecure,
			true, // httpOnly
		)

		c.JSON(http.StatusOK, gin.H{"status": "ok"})
	}
}

// sharePasswordAttemptAllowed counts one password attempt for this site from this address and answers 429 once there
// have been more than sharePasswordAttempts in sharePasswordWindow. It reuses the API's own limiter parts
// (atomicIncrScript, memFallback) as the invite-link preview limit does, and hashes the address with plain SHA-256
// for the same reason: the key only buckets a counter. With Redis down or absent, the in-process fallback counts
// per minute instead, so the guard stays bounded rather than open.
func sharePasswordAttemptAllowed(c *gin.Context, rdb *redis.Client, siteID string) bool {
	ipHash := sha256.Sum256([]byte(getClientIP(c)))
	key := "pulse:ratelimit:share_password:" + siteID + ":" + hex.EncodeToString(ipHash[:])
	retryAfter := int(sharePasswordWindow.Seconds())

	allowed := false
	if rdb != nil {
		n, err := atomicIncrScript.Run(c.Request.Context(), rdb, []string{key}, retryAfter).Int64()
		if err == nil {
			allowed = n <= sharePasswordAttempts
		} else {
			slog.Error("redis error in share password attempt limit, using in-memory fallback", "error", err)
			allowed = memFallback.Check(key, sharePasswordAttempts)
		}
	} else {
		allowed = memFallback.Check(key, sharePasswordAttempts)
	}
	if !allowed {
		c.Header("Retry-After", strconv.Itoa(retryAfter))
		apierror.RateLimitExceeded(retryAfter).Abort(c)
	}
	return allowed
}

// * validateShareSessionCookie checks for a valid share session cookie.
// * Returns true if the cookie is valid for the given site ID.
func validateShareSessionCookie(c *gin.Context, jwtSecret string, siteID string) bool {
	cookie, err := c.Cookie(shareSessionCookieName)
	if err != nil || cookie == "" {
		return false
	}

	token, err := jwt.Parse(cookie, func(token *jwt.Token) (interface{}, error) {
		if _, ok := token.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method: %v", token.Header["alg"])
		}
		return []byte(jwtSecret), nil
	}, jwt.WithAudience(AudienceShareSession))
	if err != nil || !token.Valid {
		return false
	}

	claims, ok := token.Claims.(jwt.MapClaims)
	if !ok {
		return false
	}

	// * Verify this cookie is for the correct site and is a share session
	tokenSiteID, _ := claims["site_id"].(string)
	tokenType, _ := claims["type"].(string)
	return tokenSiteID == siteID && tokenType == "share_session"
}
