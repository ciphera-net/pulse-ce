//go:build !community

package api

// * The cookie and tracker scanner and the analytics detector (pulse.ciphera.net/tools, 18-11-2026).
// * Two public routes, no account: POST starts a scan of a site's homepage (or answers it from the
// * ten-minute cache), GET reads it back while the page polls. The scan runs in a background job,
// * because the edge cuts a request at 60 s (the install check's shape, install_check.go).
// *
// * Design: an internal note (§3.3, §4).
// * Review: an internal note The checks run cheap first, and the
// * visitor limits run BEFORE the captcha is called (C6): the captcha's validate budget is shared by
// * every captcha-checked route of this pod (T10).

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"regexp"
	"sync/atomic"
	"time"

	"github.com/ciphera/captcha/pkg/client"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/privacy"
	"github.com/ciphera/pulse-backend/internal/safelog"
	"github.com/ciphera/pulse-backend/internal/sitescan"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

// SiteScanner is the scan runner's client (sitescan.Runner).
type SiteScanner interface {
	Scan(ctx context.Context, targetURL string) (*sitescan.Evidence, error)
}

// CaptchaValidator is the captcha service's token check (ciphera-captcha client.Validate).
type CaptchaValidator interface {
	Validate(token, action, ip, sessionID string) (*client.ValidationResult, error)
}

const (
	siteScanStatePrefix = "site-scan:state:"
	siteScanCachePrefix = "site-scan:host:"
	siteScanLockPrefix  = "site-scan:lock:"
	siteScanLimitPrefix = "site-scan:limit:"

	// * State and cached answers live ten minutes (design §4).
	siteScanTTL = 10 * time.Minute
	// * The job: the runner's 30 s plus two scans queued ahead of it. The lock lives a little longer,
	// * so a pod that died mid-scan frees it on its own.
	siteScanJobBudget = 90 * time.Second
	siteScanLockTTL   = siteScanJobBudget + 10*time.Second

	// * The captcha action the tool pages mint tokens for. The captcha service binds every token to
	// * one action, so a contact-form token cannot start a scan, nor the reverse.
	siteScanCaptchaAction = "site-scan"
	siteScanMinRiskScore  = 40 // * the contact form's boundary (contact.go)

	siteScanMaxBody = 2 << 10
)

// * The limits (design §4), as variables so tests can lower them.
var (
	siteScanPerHour        int64 = 10
	siteScanPerDay         int64 = 30
	siteScanDailyBudget    int64 = 600
	siteScanCaptchaPerMin  int64 = 30
	siteScanJobsPerReplica int64 = 4
)

// siteScanNow is the clock the limits are counted by: the visitor's day, the captcha budget's minute and everyone's
// day of fresh scans are keyed by it. A variable so that a test pins it (R92, 12-12-2026): on the wall clock, a test
// whose requests fell on both sides of a minute counted them in two windows, and its limit was never reached.
var siteScanNow = func() time.Time { return time.Now().UTC() }

var siteScanIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// SiteScanState is what both routes answer and what the page draws.
type SiteScanState struct {
	ID     string `json:"id,omitempty"`
	Status string `json:"status"` // running | done | error
	Host   string `json:"host,omitempty"`
	// Cached is true when the answer came from a scan of the last ten minutes.
	Cached bool `json:"cached,omitempty"`
	// Error is a code, never a sentence: busy, failed, timeout, not_public.
	Error  string           `json:"error,omitempty"`
	Result *sitescan.Result `json:"result,omitempty"`
}

type siteScanRequest struct {
	Site         string `json:"site"`
	CaptchaToken string `json:"captcha_token"`
}

// siteScanJobs counts this replica's background scans (review C8).
var siteScanJobs atomic.Int64

// MountSiteScan mounts the two routes. A nil scanner or Redis mounts nothing: the feature is absent,
// never broken. Flags carry the kill switch site-scan-disabled, which fails closed.
func MountSiteScan(router gin.IRoutes, flags features.Flags, rdb *redis.Client, scanner SiteScanner,
	captcha CaptchaValidator, resolver sitescan.Resolver, limit gin.HandlerFunc) bool {
	if scanner == nil || rdb == nil || captcha == nil || flags == nil {
		slog.Warn("site scan routes are OFF: no scan runner, Redis, captcha or flags")
		return false
	}
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	router.POST("/api/tools/site-scan", limit, StartSiteScanHandler(flags, rdb, scanner, captcha, resolver))
	router.GET("/api/tools/site-scan/:id", limit, GetSiteScanHandler(rdb))
	return true
}

func siteScanRefuse(c *gin.Context, status int, code, outcome string) {
	metrics.SiteScanTotal.WithLabelValues(outcome).Inc()
	c.JSON(status, gin.H{"error": code})
}

// StartSiteScanHandler is POST /api/tools/site-scan.
func StartSiteScanHandler(flags features.Flags, rdb *redis.Client, scanner SiteScanner, captcha CaptchaValidator,
	resolver sitescan.Resolver) gin.HandlerFunc {
	return func(c *gin.Context) {
		ctx := c.Request.Context()

		// 1. The kill switch (fails closed: until the rules load, no scans).
		if flags.Disabled(features.SiteScanDisabled, features.FailClosed) {
			siteScanRefuse(c, http.StatusServiceUnavailable, "paused", "paused")
			return
		}

		// 2. The body.
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, siteScanMaxBody)
		var req siteScanRequest
		if err := c.ShouldBindJSON(&req); err != nil || req.Site == "" || len(req.Site) > sitescan.MaxInputLength {
			c.JSON(http.StatusBadRequest, gin.H{"error": "bad_request"})
			return
		}

		// 3. The visitor's limits, before anything that costs an outside call (review C6).
		ipHash := privacy.HashIdentifier(getClientIP(c))
		if ipHash == "" {
			ipHash = "unknown"
		}
		now := siteScanNow()
		hourKey := siteScanLimitPrefix + "ip-hour:" + ipHash
		dayKey := siteScanLimitPrefix + "ip-day:" + now.Format("2006-01-02") + ":" + ipHash
		hour, err1 := incrWithin(ctx, rdb, hourKey, time.Hour)
		day, err2 := incrWithin(ctx, rdb, dayKey, 25*time.Hour)
		if err1 != nil || err2 != nil {
			slog.Error("site scan: rate limit store unavailable", "error", errors.Join(err1, err2))
			siteScanRefuse(c, http.StatusServiceUnavailable, "busy", "busy")
			return
		}
		if hour > siteScanPerHour || day > siteScanPerDay {
			siteScanRefuse(c, http.StatusTooManyRequests, "limited", "limited")
			return
		}

		// 4. The captcha: this route's share of the validate budget first, then the token.
		if req.CaptchaToken == "" {
			siteScanRefuse(c, http.StatusForbidden, "captcha", "captcha")
			return
		}
		minuteKey := siteScanLimitPrefix + "captcha-minute:" + now.Format("200601021504")
		spent, err := incrWithin(ctx, rdb, minuteKey, 2*time.Minute)
		if err != nil || spent > siteScanCaptchaPerMin {
			siteScanRefuse(c, http.StatusServiceUnavailable, "busy", "busy")
			return
		}
		result, err := captcha.Validate(req.CaptchaToken, siteScanCaptchaAction, "", "")
		// The client answers a token the service refuses (its 401) with Valid: false and NO error,
		// so Valid is what decides; every other captcha route checks it the same way. Measured on
		// production, 18-11-2026: without this check any non-empty token started a scan.
		if err != nil || result == nil || !result.Valid ||
			(result.RiskScore > 0 && result.RiskScore < siteScanMinRiskScore) {
			siteScanRefuse(c, http.StatusForbidden, "captcha", "captcha")
			return
		}

		// 5. The host: a name we may scan, resolving only to public addresses.
		host, err := sitescan.NormalizeHost(req.Site)
		if err != nil {
			siteScanRefuse(c, http.StatusUnprocessableEntity, "not_public", "not_public")
			return
		}
		dnsCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		err = sitescan.CheckPublic(dnsCtx, resolver, host)
		cancel()
		switch {
		case errors.Is(err, sitescan.ErrNoSuchSite):
			siteScanRefuse(c, http.StatusUnprocessableEntity, "no_such_site", "not_public")
			return
		case errors.Is(err, sitescan.ErrNotPublic):
			siteScanRefuse(c, http.StatusUnprocessableEntity, "not_public", "not_public")
			return
		case err != nil:
			// * By its class: the resolver's error text names the host (R90).
			slog.Warn("site scan: resolving failed", "cause", safelog.RequestCause(err))
			siteScanRefuse(c, http.StatusUnprocessableEntity, "no_such_site", "not_public")
			return
		}

		// 6. The cache: a scan of this host in the last ten minutes answers at once.
		hk := siteScanHostKey(host)
		if raw, err := rdb.Get(ctx, siteScanCachePrefix+hk).Bytes(); err == nil {
			var st SiteScanState
			if json.Unmarshal(raw, &st) == nil && st.Status == "done" {
				st.Cached = true
				metrics.SiteScanTotal.WithLabelValues("cached").Inc()
				c.JSON(http.StatusOK, st)
				return
			}
		}

		// 7. A scan of this host already running is joined, not repeated.
		if id, err := rdb.Get(ctx, siteScanLockPrefix+hk).Result(); err == nil && siteScanIDPattern.MatchString(id) {
			c.JSON(http.StatusAccepted, SiteScanState{ID: id, Status: "running", Host: host})
			return
		}

		// 8. Everyone's daily budget of fresh scans.
		budget, err := incrWithin(ctx, rdb, siteScanLimitPrefix+"day:"+now.Format("2006-01-02"), 25*time.Hour)
		if err != nil {
			siteScanRefuse(c, http.StatusServiceUnavailable, "busy", "busy")
			return
		}
		if budget > siteScanDailyBudget {
			siteScanRefuse(c, http.StatusTooManyRequests, "daily_limit", "limited")
			return
		}

		// 9. This replica's background jobs (review C8).
		if siteScanJobs.Add(1) > siteScanJobsPerReplica {
			siteScanJobs.Add(-1)
			siteScanRefuse(c, http.StatusServiceUnavailable, "busy", "busy")
			return
		}

		id, err := newSiteScanID()
		if err != nil {
			siteScanJobs.Add(-1)
			siteScanRefuse(c, http.StatusServiceUnavailable, "busy", "failed")
			return
		}
		got, err := rdb.SetNX(ctx, siteScanLockPrefix+hk, id, siteScanLockTTL).Result()
		if err != nil || !got {
			siteScanJobs.Add(-1)
			if err == nil {
				// * Lost the race to another request for the same host: join it.
				if other, err := rdb.Get(ctx, siteScanLockPrefix+hk).Result(); err == nil && siteScanIDPattern.MatchString(other) {
					c.JSON(http.StatusAccepted, SiteScanState{ID: other, Status: "running", Host: host})
					return
				}
			}
			siteScanRefuse(c, http.StatusServiceUnavailable, "busy", "busy")
			return
		}
		running := SiteScanState{ID: id, Status: "running", Host: host}
		if err := writeSiteScan(ctx, rdb, siteScanStatePrefix+id, running); err != nil {
			rdb.Del(context.Background(), siteScanLockPrefix+hk)
			siteScanJobs.Add(-1)
			siteScanRefuse(c, http.StatusServiceUnavailable, "busy", "failed")
			return
		}

		go runSiteScanJob(rdb, scanner, id, host, hk)
		c.JSON(http.StatusAccepted, running)
	}
}

// runSiteScanJob runs one scan and stores its final state; every failure is a state, never a panic.
func runSiteScanJob(rdb *redis.Client, scanner SiteScanner, id, host, hostKey string) {
	defer siteScanJobs.Add(-1)
	started := time.Now()
	bg, cancel := context.WithTimeout(context.Background(), siteScanJobBudget)
	defer cancel()
	// * Written and released on contexts of their own: bg is expired exactly when the scan overran.
	defer func() {
		wctx, wcancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer wcancel()
		rdb.Del(wctx, siteScanLockPrefix+hostKey)
	}()

	final := SiteScanState{ID: id, Host: host}
	ev, err := scanner.Scan(bg, sitescan.TargetURL(host))
	switch {
	case err == nil:
		res := sitescan.Classify(host, ev, time.Now())
		final.Status, final.Result = "done", &res
		metrics.SiteScanTotal.WithLabelValues("done").Inc()
		metrics.SiteScanDuration.Observe(time.Since(started).Seconds())
	case errors.Is(err, sitescan.ErrBusy):
		final.Status, final.Error = "error", "busy"
		metrics.SiteScanTotal.WithLabelValues("busy").Inc()
	case errors.Is(err, sitescan.ErrRefused):
		final.Status, final.Error = "error", "not_public"
		metrics.SiteScanTotal.WithLabelValues("not_public").Inc()
	case errors.Is(err, context.DeadlineExceeded) || bg.Err() != nil:
		final.Status, final.Error = "error", "timeout"
		metrics.SiteScanTotal.WithLabelValues("timeout").Inc()
	default:
		final.Status, final.Error = "error", "failed"
		metrics.SiteScanTotal.WithLabelValues("failed").Inc()
	}
	// * The log names the scan by its id and its outcome, never the host or the visitor (review C13; R90).
	slog.Info("site scan finished", "scanID", id, "status", final.Status, "error", final.Error,
		"duration_ms", time.Since(started).Milliseconds())

	wctx, wcancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer wcancel()
	if err := writeSiteScan(wctx, rdb, siteScanStatePrefix+id, final); err != nil {
		slog.Error("site scan: storing the result failed", "error", err)
		return
	}
	// * Only a finished scan is cached; a busy or failed one is not, so the next visitor tries again.
	if final.Status == "done" {
		if err := writeSiteScan(wctx, rdb, siteScanCachePrefix+hostKey, SiteScanState{Status: "done", Host: host, Result: final.Result}); err != nil {
			slog.Warn("site scan: caching the result failed", "error", err)
		}
	}
}

// GetSiteScanHandler is GET /api/tools/site-scan/:id.
func GetSiteScanHandler(rdb *redis.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		id := c.Param("id")
		if !siteScanIDPattern.MatchString(id) {
			c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
			return
		}
		raw, err := rdb.Get(c.Request.Context(), siteScanStatePrefix+id).Bytes()
		if errors.Is(err, redis.Nil) {
			c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
			return
		}
		if err != nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "busy"})
			return
		}
		var st SiteScanState
		if err := json.Unmarshal(raw, &st); err != nil {
			c.JSON(http.StatusNotFound, gin.H{"error": "not_found"})
			return
		}
		c.JSON(http.StatusOK, st)
	}
}

func writeSiteScan(ctx context.Context, rdb *redis.Client, key string, st SiteScanState) error {
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return rdb.Set(ctx, key, raw, siteScanTTL).Err()
}

// newSiteScanID is 128 random bits (review T13).
func newSiteScanID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
