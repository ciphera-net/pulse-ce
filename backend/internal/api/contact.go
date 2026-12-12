//go:build !community

package api

import (
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/ciphera/captcha/pkg/client"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/privacy"
	"github.com/ciphera/pulse-backend/internal/relay"
	"github.com/gin-gonic/gin"
)

// * Anti-bot thresholds — same rationale and values as website-backend's
// * contact handler: a human plausibly needs >2s to fill the form, and a
// * page_loaded_at older than 30 minutes forces a reload so attackers can't
// * stockpile ancient timestamps.
const (
	contactMinDwellMillis int64 = 2000
	contactMaxDwellMillis int64 = 30 * 60 * 1000

	// * Captcha risk scores are 0-100, higher = more human-like; 40 is the
	// * medium_risk boundary.
	contactMinCaptchaRiskScore = 40
)

// * Allowed topics for the Pulse contact form. The topic is carried in the
// * email subject; everything lands in the single ContactRecipient inbox.
var allowedContactTopics = map[string]bool{
	"Sales & Enterprise": true,
	"Technical Support":  true,
	"Billing":            true,
	"Security":           true,
	"Feedback":           true,
	"Other":              true,
}

// * ContactRequest is the /api/contact submission body.
type ContactRequest struct {
	Name    string `json:"name"`
	Email   string `json:"email"`
	Company string `json:"company,omitempty"`
	Topic   string `json:"topic"`
	Message string `json:"message"`

	// * Captcha fields — token preferred, id+solution fallback.
	CaptchaID       string `json:"captcha_id"`
	CaptchaSolution string `json:"captcha_solution"`
	CaptchaToken    string `json:"captcha_token"`

	// * Honeypot: CSS-hidden field real users never touch; any value marks
	// * the submission as automated.
	Honeypot string `json:"website,omitempty"`

	// * PageLoadedAt: client timestamp (unix ms) captured on mount; the
	// * server enforces a plausible dwell window before accepting.
	PageLoadedAt int64 `json:"page_loaded_at,omitempty"`
}

var contactEmailRegex = regexp.MustCompile(`^[a-zA-Z0-9._%+\-]+@[a-zA-Z0-9.\-]+\.[a-zA-Z]{2,}$`)

// * contactLogIPDigest is the only form of the client IP the contact handler
// * may log: a short prefix of the keyed hash the rate limiters use, enough to
// * correlate repeated rejections without writing the address to a log sink.
func contactLogIPDigest(c *gin.Context) string {
	d := privacy.HashIdentifier(getClientIP(c))
	if len(d) > 12 {
		d = d[:12]
	}
	return d
}

// * stripHeaderChars removes CR/LF to prevent email header injection.
func stripHeaderChars(s string) string {
	return strings.NewReplacer("\r", "", "\n", "").Replace(s)
}

// * ContactHandler handles Pulse contact form submissions.
// * POST /api/contact — public, rate-limited at registration, captcha-gated
// * here. Email goes out via Relay (never direct SMTP) with the submitter as
// * Reply-To.
func ContactHandler(relayClient *relay.Client, cfg *config.Config, captchaClient *client.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		if relayClient == nil || !relayClient.Enabled() {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "email service not configured"})
			return
		}

		var req ContactRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body"})
			return
		}

		// * Honeypot: report success so bots don't learn they were caught,
		// * but never send anything.
		if strings.TrimSpace(req.Honeypot) != "" {
			slog.Warn("contact honeypot tripped, dropping submission", "ip_digest", contactLogIPDigest(c))
			c.JSON(http.StatusOK, gin.H{"message": "Message sent successfully"})
			return
		}

		// * Dwell window: spoofable, but it stops the laziest automation.
		if req.PageLoadedAt > 0 {
			dwell := time.Now().UnixMilli() - req.PageLoadedAt
			if dwell < contactMinDwellMillis || dwell > contactMaxDwellMillis {
				slog.Warn("contact form implausible dwell time", "dwell_ms", dwell, "ip_digest", contactLogIPDigest(c))
				c.JSON(http.StatusBadRequest, gin.H{"error": "please take a moment before submitting the form"})
				return
			}
		}

		req.Name = strings.TrimSpace(req.Name)
		req.Email = strings.TrimSpace(req.Email)
		req.Company = strings.TrimSpace(req.Company)
		req.Topic = strings.TrimSpace(req.Topic)
		req.Message = strings.TrimSpace(req.Message)

		if len(req.Name) < 2 || len(req.Name) > 100 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "name must be between 2 and 100 characters"})
			return
		}
		if !contactEmailRegex.MatchString(req.Email) {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid email address"})
			return
		}
		if len(req.Company) > 200 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "company must be at most 200 characters"})
			return
		}
		if !allowedContactTopics[req.Topic] {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid topic"})
			return
		}
		if len(req.Message) < 10 || len(req.Message) > 2000 {
			c.JSON(http.StatusBadRequest, gin.H{"error": "message must be between 10 and 2000 characters"})
			return
		}

		// * Captcha verification — token preferred (Validate), id+solution
		// * fallback (Verify). IP binding stays DISABLED (empty string) for
		// * the same reason as website-backend: the CDN-edge TrustedProxies
		// * mismatch makes c.ClientIP() disagree with the IP the captcha
		// * service hashed at solve time, 401-ing every legitimate user.
		ipDigest := contactLogIPDigest(c)
		if req.CaptchaToken != "" {
			result, err := captchaClient.Validate(req.CaptchaToken, "contact", "", "")
			if err != nil || result == nil || !result.Valid {
				slog.Warn("contact captcha token validation failed", "error", err, "ip_digest", ipDigest)
				c.JSON(http.StatusForbidden, gin.H{"error": "Invalid captcha token"})
				return
			}
			if result.RiskScore > 0 && result.RiskScore < contactMinCaptchaRiskScore {
				slog.Warn("contact captcha risk score too low",
					"score", result.RiskScore, "classification", result.RiskClassification, "ip_digest", ipDigest)
				c.JSON(http.StatusForbidden, gin.H{"error": "please solve a new captcha and try again"})
				return
			}
		} else if req.CaptchaID != "" && req.CaptchaSolution != "" {
			if _, err := captchaClient.Verify(req.CaptchaID, req.CaptchaSolution, "contact"); err != nil {
				slog.Warn("contact captcha verification failed", "error", err, "ip_digest", ipDigest)
				c.JSON(http.StatusForbidden, gin.H{"error": "Invalid captcha or verification failed"})
				return
			}
		} else {
			c.JSON(http.StatusBadRequest, gin.H{
				"error":           "Captcha required",
				"require_captcha": true,
			})
			return
		}

		safeEmail := stripHeaderChars(req.Email)

		// The pulse_contact shell template renders the submission as ledger
		// rows + a message block (02-09-2026 all-mail ruling). Values travel
		// as template data — iris html-escapes them and sanitises the subject
		// line, so only the Reply-To header still needs the CR/LF strip.
		if err := relayClient.SendWithReplyTo(
			c.Request.Context(), cfg.ContactRecipient, safeEmail,
			relay.TemplateContact, map[string]interface{}{
				"name":    req.Name,
				"email":   req.Email,
				"company": req.Company,
				"topic":   req.Topic,
				"message": req.Message,
			},
		); err != nil {
			slog.Error("contact email send failed", "error", err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to send message"})
			return
		}

		c.JSON(http.StatusOK, gin.H{"message": "Message sent successfully"})
	}
}
