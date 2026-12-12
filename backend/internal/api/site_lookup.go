package api

// * The look at a typed address on the Pulse sign-up page (02-12-2026). The page asks which site a
// * visitor wants to measure before there is an account, and shows what it found: the site's name
// * and what it runs on. One public route, no account, answered in one request.
// *
// * Plan: an internal note (D2).
// * Review: an internal note
// *
// * It is the site scan's pattern (site_scan.go) with a far cheaper job, one bounded read of a homepage
// * through the guarded client where the scan drives a browser for half a minute, and so without the
// * captcha: what holds it is the kill switch, the visitor's limits, everyone's daily budget, this
// * replica's cap and the cache per host. The checks run cheap first.
// *
// * 🔴 Signing up never depends on this route. Every answer but "found" and "invalid" makes the page
// * offer to go on with the address as typed, so a refusal here costs a visitor nothing but the preview.
// *
// * 🔴 No host is logged and no metric carries one: the address is the choice of somebody who is about
// * to sign up. It travels in the request's body, so it is in no access log either.
// *
// * 🔴 Another website must not be able to spend our looks through its own visitors' browsers (every
// * visitor a fresh address with a fresh limit, each look a read of a page that website chose). Two rules
// * close that, and neither leans on the browser's CORS check alone: the body must be sent as
// * application/json, which no cross-site form can do and which a script may only do after a preflight
// * that CORSMiddleware refuses to other origins; and a request that names an Origin must name one of
// * ours (SITE_LOOKUP_ORIGINS), read here on the server. A caller with no Origin is not a browser on
// * somebody else's page; it is held by its own limits like everybody.

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ciphera/pulse-backend/internal/detect"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/privacy"
	"github.com/ciphera/pulse-backend/internal/sitepicture"
	"github.com/ciphera/pulse-backend/internal/sitescan"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

// PathSiteLookup is the route. CORSMiddleware answers it for the sign-up page's origin (SITE_LOOKUP_ORIGINS).
const PathSiteLookup = "/api/tools/site-lookup"

// PathSiteLookupPicture answers a picture ticket the look gave (05-12-2026, site_picture.go). CORSMiddleware answers
// it as it answers the look.
const PathSiteLookupPicture = "/api/tools/site-lookup/picture"

// SiteLooker reads one site's homepage (detect.LookupSite). An error means the site gave no HTTP answer.
type SiteLooker interface {
	Lookup(ctx context.Context, host string) (*detect.Site, error)
}

// SiteLookerFunc adapts a function to SiteLooker.
type SiteLookerFunc func(ctx context.Context, host string) (*detect.Site, error)

func (f SiteLookerFunc) Lookup(ctx context.Context, host string) (*detect.Site, error) {
	return f(ctx, host)
}

const (
	siteLookupCachePrefix = "site-lookup:host:"
	siteLookupLimitPrefix = "site-lookup:limit:"

	// * A site that answered is remembered for ten minutes, as a scan is. One that did not is asked again
	// * after a minute: the visitor may be fixing a typo, or the site may be coming up.
	siteLookupFoundTTL = 10 * time.Minute
	siteLookupMissTTL  = time.Minute

	// * The whole look, both addresses (host, then www.host). The page stops waiting at about the same time.
	siteLookupBudget = 8 * time.Second

	siteLookupMaxBody = 1 << 10
)

// * The limits, as variables so tests can lower them. A real visitor looks up one to three addresses.
var (
	siteLookupPerHour     int64 = 30
	siteLookupPerDay      int64 = 100
	siteLookupDailyBudget int64 = 5000
	siteLookupPerReplica  int64 = 8
)

// SiteLookupAnswer is what the route answers with 200 and what the sign-up page draws.
type SiteLookupAnswer struct {
	// Status is "found" (the address gave an HTTP answer) or "unreachable" (it gave none).
	Status string `json:"status"`
	// Host is the address as Pulse would register it: lower case, ASCII, no leading "www.".
	Host string `json:"host"`
	// FinalHost is where the visit ended when that is another host (a redirect to another domain).
	FinalHost string `json:"final_host,omitempty"`
	// Name is what the site calls itself. A stranger's text: draw it as text.
	Name     string              `json:"name,omitempty"`
	Platform *SiteLookupPlatform `json:"platform,omitempty"`
	// Picture is a ticket to the first screen of the site's home page, only when the page asked for one and one is
	// being drawn or exists (site_picture.go). It is this asker's: it is never kept in the cache below.
	Picture string `json:"picture,omitempty"`
}

// SiteLookupPlatform names what the site runs on: an id of internal/detect's rules and how it is written.
type SiteLookupPlatform struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type siteLookupRequest struct {
	Site string `json:"site"`
	// Picture: the page will show the site's first screen, so draw one (05-12-2026). A page that shows none never
	// asks, so no stranger's page is drawn for nobody.
	Picture bool `json:"picture"`
}

// siteLookCacheEntry is what the cache keeps of a look: its answer, and the host whose home page answered (the bare
// host or its www., or where a redirect ended), which the picture is drawn from and the page is never told. An
// entry written before the picture existed decodes with Answered empty.
type siteLookCacheEntry struct {
	SiteLookupAnswer
	Answered string `json:"answered,omitempty"`
}

// siteLookups counts this replica's looks in flight.
var siteLookups atomic.Int64

// SiteLookupOrigins reads SITE_LOOKUP_ORIGINS (comma-separated) into the set of origins that may ask the
// route from a browser. CORSMiddleware and the route read the same set.
func SiteLookupOrigins(list string) map[string]bool {
	origins := map[string]bool{}
	for _, o := range strings.Split(list, ",") {
		if trimmed := strings.TrimSpace(o); trimmed != "" {
			origins[trimmed] = true
		}
	}
	return origins
}

// MountSiteLookup mounts the route. A nil looker, Redis or flags mounts nothing: the feature is absent,
// never broken. Flags carry the kill switch site-lookup-disabled, which fails closed. origins is
// SiteLookupOrigins of the configuration. pictures draws the site's first screen when the page asks; nil draws
// none, and then the picture route is not mounted either.
func MountSiteLookup(router gin.IRoutes, flags features.Flags, rdb *redis.Client, looker SiteLooker,
	resolver sitescan.Resolver, limit gin.HandlerFunc, origins map[string]bool, pictures *sitepicture.Service) bool {
	if looker == nil || rdb == nil || flags == nil {
		slog.Warn("site look-up route is OFF: no looker, Redis or flags")
		return false
	}
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	router.POST(PathSiteLookup, limit, SiteLookupHandler(flags, rdb, looker, resolver, origins, pictures))
	if pictures != nil {
		router.POST(PathSiteLookupPicture, limit, SiteLookupPictureHandler(pictures, origins))
	}
	return true
}

func siteLookupRefuse(c *gin.Context, status int, code, outcome string) {
	metrics.SiteLookupTotal.WithLabelValues(outcome).Inc()
	c.JSON(status, gin.H{"error": code})
}

// siteLookupFromBrowser applies the two rules of the top of this file (an Origin must be ours, the body must be JSON)
// and answers the refusal itself. Both refusals come before anything is counted or read.
func siteLookupFromBrowser(c *gin.Context, origins map[string]bool) bool {
	if origin := c.GetHeader("Origin"); origin != "" && !origins[origin] {
		c.JSON(http.StatusForbidden, gin.H{"error": "forbidden"})
		return false
	}
	if !strings.HasPrefix(c.GetHeader("Content-Type"), "application/json") {
		c.JSON(http.StatusUnsupportedMediaType, gin.H{"error": "bad_request"})
		return false
	}
	return true
}

// SiteLookupHandler is POST /api/tools/site-lookup.
func SiteLookupHandler(flags features.Flags, rdb *redis.Client, looker SiteLooker, resolver sitescan.Resolver,
	origins map[string]bool, pictures *sitepicture.Service) gin.HandlerFunc {
	return func(c *gin.Context) {
		ctx := c.Request.Context()
		// * An answer is one visitor's, for one moment: nothing between us and the page may keep it.
		c.Header("Cache-Control", "no-store")

		// 0. Who may ask from a browser, and how (see the top of this file).
		if !siteLookupFromBrowser(c, origins) {
			return
		}

		// 1. The kill switch (fails closed: until the rules load, no page is read).
		if flags.Disabled(features.SiteLookupDisabled, features.FailClosed) {
			siteLookupRefuse(c, http.StatusServiceUnavailable, "paused", "paused")
			return
		}

		// 2. The body.
		c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, siteLookupMaxBody)
		var req siteLookupRequest
		if err := c.ShouldBindJSON(&req); err != nil || req.Site == "" || len(req.Site) > sitescan.MaxInputLength {
			c.JSON(http.StatusBadRequest, gin.H{"error": "bad_request"})
			return
		}

		// 3. The visitor's limits, before anything that costs an outside call.
		ipHash := privacy.HashIdentifier(getClientIP(c))
		if ipHash == "" {
			ipHash = "unknown"
		}
		within, err := siteLookWithinLimits(ctx, rdb, "ip", ipHash)
		if err != nil {
			slog.Error("site look-up: rate limit store unavailable", "error", err)
			siteLookupRefuse(c, http.StatusServiceUnavailable, "busy", "busy")
			return
		}
		if !within {
			siteLookupRefuse(c, http.StatusTooManyRequests, "limited", "limited")
			return
		}

		// 4. The host: a name a site can have, without the "www." a visitor may have typed.
		host, err := sitescan.SiteHost(req.Site)
		if err != nil {
			siteLookupRefuse(c, http.StatusUnprocessableEntity, "invalid", "invalid")
			return
		}

		// 5 to 8. The kept answer, everyone's budget, this replica's cap, the look itself (siteLook counts
		// each outcome).
		answer, answered, refused := siteLook(ctx, rdb, looker, resolver, host)
		switch refused {
		case "limited":
			c.JSON(http.StatusTooManyRequests, gin.H{"error": "limited"})
		case "busy":
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "busy"})
		default:
			// 9. The site's first screen, when the page will show it (site_picture.go). Limited per visitor by
			// the hashed address the look's limits use; the ticket itself is not tied to it.
			if req.Picture && answer.Status == "found" {
				answer.Picture = pictures.Ask(ctx, sitepicture.DoorPublic, ipHash, host, pictureTarget(answered))
			}
			c.JSON(http.StatusOK, answer)
		}
	}
}

// siteLookWithinLimits counts one look for who and says whether it is within the hourly and the daily
// limit. kind names whose limits these are: "ip" for a visitor of the public route (who is the hashed
// address), "user" for a signed-in person in the app. An error means the limit store did not answer.
func siteLookWithinLimits(ctx context.Context, rdb *redis.Client, kind, who string) (bool, error) {
	now := time.Now().UTC()
	hour, err1 := incrWithin(ctx, rdb, siteLookupLimitPrefix+kind+"-hour:"+who, time.Hour)
	day, err2 := incrWithin(ctx, rdb, siteLookupLimitPrefix+kind+"-day:"+now.Format("2006-01-02")+":"+who, 25*time.Hour)
	if err1 != nil || err2 != nil {
		return false, errors.Join(err1, err2)
	}
	return hour <= siteLookupPerHour && day <= siteLookupPerDay, nil
}

// siteLook is the part of a look that both doors share (the public route and the app's): the kept
// answer, everyone's daily budget of fresh looks, this replica's cap, then the look itself and keeping
// what it found. refused is "" with an answer, or what stopped the look: "limited" (the budget) or
// "busy" (the cap, or the limit store did not answer). answered is the host whose home page answered a
// found look (see siteLookCacheEntry). Every outcome is counted here, once.
func siteLook(ctx context.Context, rdb *redis.Client, looker SiteLooker, resolver sitescan.Resolver, host string) (answer SiteLookupAnswer, answered string, refused string) {
	// The cache: a look at this host a moment ago answers at once.
	cacheKey := siteLookupCachePrefix + siteScanHostKey(host)
	if raw, err := rdb.Get(ctx, cacheKey).Bytes(); err == nil {
		var cached siteLookCacheEntry
		if json.Unmarshal(raw, &cached) == nil && cached.Host == host && (cached.Status == "found" || cached.Status == "unreachable") {
			metrics.SiteLookupTotal.WithLabelValues("cached").Inc()
			cached.Picture = "" // never another asker's ticket (none is ever written; this keeps it so)
			return cached.SiteLookupAnswer, cached.Answered, ""
		}
	}

	// Everyone's daily budget of fresh looks.
	budget, err := incrWithin(ctx, rdb, siteLookupLimitPrefix+"day:"+time.Now().UTC().Format("2006-01-02"), 25*time.Hour)
	if err != nil {
		metrics.SiteLookupTotal.WithLabelValues("busy").Inc()
		return SiteLookupAnswer{}, "", "busy"
	}
	if budget > siteLookupDailyBudget {
		metrics.SiteLookupTotal.WithLabelValues("limited").Inc()
		return SiteLookupAnswer{}, "", "limited"
	}

	// This replica's looks in flight.
	if siteLookups.Add(1) > siteLookupPerReplica {
		siteLookups.Add(-1)
		metrics.SiteLookupTotal.WithLabelValues("busy").Inc()
		return SiteLookupAnswer{}, "", "busy"
	}
	defer siteLookups.Add(-1)

	// The look itself.
	started := time.Now()
	lookCtx, cancel := context.WithTimeout(ctx, siteLookupBudget)
	answer, answered = lookAtSite(lookCtx, looker, resolver, host)
	cancel()
	metrics.SiteLookupTotal.WithLabelValues(answer.Status).Inc()
	metrics.SiteLookupDuration.Observe(time.Since(started).Seconds())

	// * A visitor who left takes the answer with them: nothing is kept from a look that was cut short.
	if ctx.Err() == nil {
		ttl := siteLookupFoundTTL
		if answer.Status != "found" {
			ttl = siteLookupMissTTL
		}
		if raw, err := json.Marshal(siteLookCacheEntry{SiteLookupAnswer: answer, Answered: answered}); err == nil {
			wctx, wcancel := context.WithTimeout(context.Background(), 2*time.Second)
			if err := rdb.Set(wctx, cacheKey, raw, ttl).Err(); err != nil {
				slog.Warn("site look-up: caching the answer failed", "error", err)
			}
			wcancel()
		}
	}
	return answer, answered, ""
}

// lookAtSite reads host's homepage, and www.host's when host gave no answer. A name that does not
// resolve, or resolves to an address that is not public, is not asked at all; the guarded client checks
// every address again at the moment it connects, redirects included (internal/safehttp). answered is the
// host where the visit to a found site ended (its www., or another domain after a redirect).
func lookAtSite(ctx context.Context, looker SiteLooker, resolver sitescan.Resolver, host string) (SiteLookupAnswer, string) {
	for _, candidate := range []string{host, "www." + host} {
		if ctx.Err() != nil {
			break
		}
		dnsCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		err := sitescan.CheckPublic(dnsCtx, resolver, candidate)
		cancel()
		if err != nil {
			continue
		}
		site, err := looker.Lookup(ctx, candidate)
		if err != nil || site == nil {
			continue
		}
		answer := SiteLookupAnswer{Status: "found", Host: host, Name: site.Name}
		if final := sitescan.WithoutWWW(site.FinalHost); final != "" && final != host {
			answer.FinalHost = final
		}
		if site.Framework != "" {
			name := detect.FrameworkName(site.Framework)
			if name == "" {
				name = site.Framework
			}
			answer.Platform = &SiteLookupPlatform{ID: site.Framework, Name: name}
		}
		answered := strings.ToLower(site.FinalHost)
		if answered == "" {
			answered = candidate
		}
		return answer, answered
	}
	return SiteLookupAnswer{Status: "unreachable", Host: host}, ""
}

// pictureTarget is the home page a picture is drawn from: where the look's visit ended. "" when the look did not
// say (an answer kept before the picture existed): then the picture is asked for nothing and none is drawn.
func pictureTarget(answered string) string {
	if answered == "" {
		return ""
	}
	return "https://" + answered + "/"
}
