package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/detect"
	"github.com/ciphera/pulse-backend/internal/messaging"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// * The setup link email (POST /api/v1/sites/:id/setup-link, 07-12-2026; an internal note
// * plan.md, section 7.5, E1 A): on a phone the setup offers "Email me the link", and this route has Iris email the
// * signed-in person's own address a link back to the site's setup, to finish at a computer. The phone then says the
// * link is on its way to the person's address, which the dashboard knows from the session; this route never sees an
// * address (Iris resolves it from the person's id).
// *
// * 🔑 Nothing the client sends reaches the email. The route reads the site in its path and the session, and refuses any
// * body but none or {}. The domain is the site's own row; the platform is a display name from detect's fixed list,
// * looked up from the platform stored on the site (setupLinkPlatform), or none, and the email then says "your
// * platform"; the link is FRONTEND_URL (the dashboard, never PULSE_APP_URL, the API host) and the site's id.
// *
// * Answers:
// *   - 202 {"sent": true}: Iris holds the event, so the email is on its way (the drain sends within half a minute).
// *   - 429 {"error": "rate_limited", "retry_after_seconds": N} and Retry-After: the person asked 5 times in the hour.
// *   - 503 {"error": "busy"}: the limit store did not answer, so nothing was sent (an uncounted email is the wrong
// *     failure).
// *   - 502 {"error": "not_sent"}: Iris did not take the event, so nothing was sent. Never spooled for later
// *     (database.Client.ProduceRequestedEvent): the person is told now and can ask again.
// *   - the group's 401 (no session), 403 (the role lacks sites.edit, the right the setup screen needs to act on a site,
// *     or the site is in another team) and 404 (no such site, or one waiting to be deleted), and 400 for a malformed id
// *     or a body.

const (
	// setupLinkPerHour is how many setup link emails one person gets in an hour, whatever the site or team.
	setupLinkPerHour = 5
	// setupLinkWindow is the hour: it starts at the person's first request, a fixed window as the look-ups count.
	setupLinkWindow = time.Hour
	// setupLinkLimitPrefix keys the count by the person's Ciphera ID user id, so both replicas count together.
	setupLinkLimitPrefix = "setup-link-email:hour:"
	// setupLinkMaxBody is the most a request may carry: "{}" and some room for whitespace. Anything more is not ours.
	setupLinkMaxBody = 64
)

// setupLinkCountScript counts one request in the person's hour and answers the count and the milliseconds left in the
// hour, in one step. The window's expiry is set by the first request; a key that ever lost its expiry gets it back,
// so a count can never stay forever.
var setupLinkCountScript = redis.NewScript(`
local n = redis.call("INCR", KEYS[1])
local ttl = redis.call("PTTL", KEYS[1])
if n == 1 or ttl < 0 then
	redis.call("PEXPIRE", KEYS[1], ARGV[1])
	ttl = tonumber(ARGV[1])
end
return {n, ttl}
`)

// setupLinkStore is what the route reads and produces with: the database in production.
type setupLinkStore interface {
	SiteAccessStore
	ProduceRequestedEvent(ctx context.Context, organizationID string, typ notifications.NotificationType,
		payload json.RawMessage, linkURL string, opts messaging.ProduceOpts) (string, error)
}

// setupLinkPlatform is the display name of the site's stored platform, from detect's fixed list, or "" when the site has
// none or one the list does not name (a platform a person picked that Pulse cannot detect): the email then says "your
// platform". The stored id itself never travels: it is set by a client (PUT /sites/:id/framework).
func setupLinkPlatform(site *database.Site) string {
	if site.DetectedFramework == nil {
		return ""
	}
	return detect.FrameworkName(*site.DetectedFramework)
}

// setupLinkURL is the site's setup in the dashboard: its own page, which shows the setup in place of the blocks until
// the first visit (the dashboard's DashboardSetup), and for a person whose session is on another of their teams offers
// the switch to the site's team. Built from FRONTEND_URL and the site's id alone.
func setupLinkURL(frontendURL, siteID string) string {
	return strings.TrimRight(frontendURL, "/") + "/sites/" + url.PathEscape(siteID)
}

// setupLinkNoBody reports whether the request carries no body, or exactly an empty object. The whole body is read and
// parsed as one value, so trailing bytes ("{}}"), null and a second value are refused like any other body.
func setupLinkNoBody(c *gin.Context) bool {
	raw, err := io.ReadAll(http.MaxBytesReader(c.Writer, c.Request.Body, setupLinkMaxBody))
	if err != nil {
		return false
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return true
	}
	var obj map[string]json.RawMessage
	// json.Unmarshal refuses anything after the first value; null leaves obj nil.
	return json.Unmarshal(trimmed, &obj) == nil && obj != nil && len(obj) == 0
}

func setupLinkAnswer(c *gin.Context, outcome string, status int, body gin.H) {
	metrics.SetupLinkEmailsTotal.WithLabelValues(outcome).Inc()
	c.JSON(status, body)
}

// SetupLinkEmailHandler is POST /api/v1/sites/:id/setup-link. A nil Redis answers every request busy: the limit cannot
// be kept, so nothing is sent.
func SetupLinkEmailHandler(store setupLinkStore, rdb *redis.Client, frontendURL string) gin.HandlerFunc {
	return func(c *gin.Context) {
		// * An answer is one person's, for one moment.
		c.Header("Cache-Control", "no-store")

		userID, ok := requireUserID(c)
		if !ok {
			return
		}
		siteID, ok := RequireUUIDParam(c, "id")
		if !ok {
			return
		}
		if !setupLinkNoBody(c) {
			BadRequest(c, "This request takes no body")
			return
		}
		site := verifySiteOwnership(c, store, siteID)
		if site == nil {
			return
		}
		if site.DeletedAt != nil || site.OrganizationID == nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "Site not found"})
			return
		}

		// * The person's hour, counted before anything is sent and only for a request that names a site of theirs.
		if rdb == nil {
			slog.Error("setup link email: no limit store; nothing sent", "site_id", site.ID)
			setupLinkAnswer(c, "busy", http.StatusServiceUnavailable, gin.H{"error": "busy"})
			return
		}
		ctx := c.Request.Context()
		counted, err := setupLinkCountScript.Run(ctx, rdb, []string{setupLinkLimitPrefix + userID},
			setupLinkWindow.Milliseconds()).Int64Slice()
		if err != nil || len(counted) != 2 {
			slog.Error("setup link email: the limit store did not answer; nothing sent", "site_id", site.ID, "error", err)
			setupLinkAnswer(c, "busy", http.StatusServiceUnavailable, gin.H{"error": "busy"})
			return
		}
		if counted[0] > setupLinkPerHour {
			wait := int(math.Ceil(float64(counted[1]) / 1000))
			if wait < 1 {
				wait = 1
			}
			c.Header("Retry-After", strconv.Itoa(wait))
			setupLinkAnswer(c, "limited", http.StatusTooManyRequests, gin.H{"error": "rate_limited", "retry_after_seconds": wait})
			return
		}

		payload, err := json.Marshal(notifications.IdentitySetupLinkPayload{Domain: site.Domain, Platform: setupLinkPlatform(site)})
		if err != nil {
			slog.Error("setup link email: the payload could not be built; nothing sent", "site_id", site.ID, "error", err)
			setupLinkAnswer(c, "failed", http.StatusInternalServerError, gin.H{"error": "not_sent"})
			return
		}
		siteRef := site.ID
		// * The person asked: leaving the page right after does not take the email back. The produce has its own
		// * per-attempt timeouts (internal/iris).
		eventID, err := store.ProduceRequestedEvent(context.WithoutCancel(ctx), *site.OrganizationID,
			notifications.IdentitySetupLink, payload, setupLinkURL(frontendURL, site.ID),
			messaging.ProduceOpts{SiteID: &siteRef, Recipients: []messaging.Subject{{SubjectType: messaging.SubjectTypeUser, SubjectRef: userID}}})
		if err != nil {
			slog.Error("setup link email: Iris did not take it; nothing sent", "site_id", site.ID, "error", err)
			setupLinkAnswer(c, "failed", http.StatusBadGateway, gin.H{"error": "not_sent"})
			return
		}
		slog.Info("setup link email: sent", "site_id", site.ID, "event_id", eventID)
		setupLinkAnswer(c, "sent", http.StatusAccepted, gin.H{"sent": true})
	}
}
