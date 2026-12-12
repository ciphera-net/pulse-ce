package api

import (
	"context"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
	"golang.org/x/net/idna"

	"github.com/ciphera/pulse-backend/internal/apikey"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/permissions"
	"github.com/ciphera/pulse-backend/internal/sitescan"
)

// * "Connect to Pulse" in the WordPress plugin: the authorization code with PKCE (ruling R187), the approval card's
// * backend, the code swap, and the status token the plugin reads its site's install status with (R188). The
// * contract is an internal note section 2 (the §-numbers below are
// * its); the security review an internal note (the S-numbers).
// *
// * This file holds the routes that take no session (authorize, preview, cancel, token, status, revoke) and the mount;
// * wordpress_connect_session.go holds the card's two session routes and the site's connection list.
// *
// * 🔴 What holds it:
// *   - authorize never redirects anywhere but Pulse's own app (S2): its only Location values are on FRONTEND_URL. The
// *     browser goes back to WordPress only from the redirect an approve or a cancel answers, after a person's click.
// *   - The return address is the plugin's own admin page on the exact host being connected (S1, R187).
// *   - The code is spent with GETDEL before its verifier is compared (S12): a wrong verifier burns it.
// *   - The status route answers one byte-identical 401 for every refusal (S6) and three fields (S7, R188).
// *   - No log line and no metric label carries a host, the return, the state, a challenge, a verifier, a code, a token
// *     or an address (S11).
// *   - No route here makes an outbound request or resolves a name (S9).

const (
	wpAuthorizePath = "/oauth/wordpress/authorize"
	wpTokenPath     = "/oauth/wordpress/token"
	wpStatusPath    = "/oauth/wordpress/status"
	wpRevokePath    = "/oauth/wordpress/revoke"
	wpRequestsPath  = "/api/v1/connect/wordpress/requests"

	wpPendingTTL  = 30 * time.Minute
	wpCodeTTL     = 10 * time.Minute
	wpCodeUsedTTL = 10 * time.Minute

	wpMaxQuery      = 4096
	wpMaxSite       = 300
	wpMaxReturn     = 1024
	wpMaxReturnPath = 512
	wpMaxJSONBody   = 4 << 10

	// wpReturnPathSuffix and wpReturnQuery are the plugin's own admin page (§2.1, rules 2 and 3).
	wpReturnPathSuffix = "/wp-admin/admin.php"
	wpReturnQuery      = "page=pulse-analytics"
)

var (
	wpStateRe     = regexp.MustCompile(`^[A-Za-z0-9_-]{32,128}$`)
	wpChallengeRe = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	// wpVersionRe is the plugin's version, as the table's CHECK has it.
	wpVersionRe = regexp.MustCompile(`^[0-9]{1,3}(\.[0-9]{1,3}){1,3}$`)
)

// * The reasons a card may send back to WordPress (§2.5). Anything else is "cancelled".
var wpCancelReasons = map[string]bool{
	"cancelled": true, "taken": true, "limit": true, "pending_deletion": true, "no_permission": true,
	"not_public": true, "not_available": true,
}

func wpPendingKey(id string) string      { return "pulse:wpconnect:pending:" + id }
func wpCodeKey(h string) string          { return "pulse:wpconnect:code:" + h }
func wpCodeUsedKey(h string) string      { return "pulse:wpconnect:codeused:" + h }
func wpLimitKey(name, key string) string { return "pulse:ratelimit:wpconnect:" + name + ":" + key }

// ---------- the limits (§2.14) ----------

// wpLimiter is one fixed-window limit of the surface, through the shared INCR+EXPIRE script and its in-memory
// fallback (mcp_oauth.go's limiter). step and tripped are the metric cell a trip counts in: every pair is warmed at
// zero by metrics.WordPressConnectOutcomes (TestWordPressConnectLimitersHaveWarmCells).
type wpLimiter struct {
	name    string
	step    string
	tripped string
	limit   int
	window  time.Duration
}

var wpLimiters []*wpLimiter

func newWPLimiter(name, step, tripped string, limit int, window time.Duration) *wpLimiter {
	l := &wpLimiter{name: name, step: step, tripped: tripped, limit: limit, window: window}
	wpLimiters = append(wpLimiters, l)
	return l
}

// * Keys are chosen so that many WordPress sites behind one hosting address never share a limit on a valid call
// * (S10): a valid swap is limited by its code, a valid status read by its token, and only a call whose credential
// * Pulse does not recognise (malformed, or naming no code or connection Pulse holds) is limited by the address
// * (always hashed: ipKey). A well-formed code is not proof of anything: its checksum is CRC32, so anyone can mint
// * codes without end, each with a token limit of its own, and only token_unknown holds them.
var (
	wpLimAuthorize      = newWPLimiter("authorize", "authorize", "rate_limited", 30, time.Minute)
	wpLimPreview        = newWPLimiter("preview", "preview", "rate_limited", 120, time.Minute)
	wpLimCancel         = newWPLimiter("cancel", "cancel", "rate_limited", 30, time.Minute)
	wpLimToken          = newWPLimiter("token", "token", "rate_limited", 5, time.Minute)
	wpLimTokenMalformed = newWPLimiter("token_malformed", "token", "rate_limited_malformed", 60, time.Minute)
	wpLimTokenUnknown   = newWPLimiter("token_unknown", "token", "rate_limited_unknown", 60, time.Minute)
	wpLimStatus         = newWPLimiter("status", "status", "rate_limited", 20, time.Minute)
	wpLimStatusUnknown  = newWPLimiter("status_unknown", "status", "rate_limited_unknown", 60, time.Minute)
	wpLimRevoke         = newWPLimiter("revoke", "revoke", "rate_limited", 120, time.Minute)
)

// ---------- the surface ----------

// WordPressConnect is the surface's state. DB, Redis, Flags and Perms are the server's; Pictures asks for a new site's
// first picture as POST /sites does (nil asks for none).
type WordPressConnect struct {
	DB          *database.Client
	Redis       *redis.Client
	Flags       features.Flags
	Perms       RolePermissions
	Pictures    *SitePictureTrigger
	FrontendURL string
	Now         func() time.Time

	// afterSiteCreated is a test seam: it runs in an approval between making the site and spending the request.
	afterSiteCreated func()
}

func (w *WordPressConnect) wpNow() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return time.Now()
}

func (w *WordPressConnect) wpFrontend() string { return strings.TrimRight(w.FrontendURL, "/") }

// MountWordPressConnect mounts the whole surface (B1). Every route of §2 but authorize is registered through ONE group
// whose first handler is the wordpress-connect-disabled kill switch, so a route added later is gated by construction
// (TestWordPressConnectSurfaceIsOneFlag lists them all and fails on one it does not know). authorize stands outside the
// group on purpose (S18): engaged, it sends the browser to Pulse's "not taking new connections" card instead of
// leaving a person on a JSON 404 of the API's host.
//
// It is NOT part of MountMCPSurface: mcp-disabled does not stop it, and wordpress-connect-disabled does not stop MCP.
func MountWordPressConnect(router *gin.Engine, cfg *config.Config, flags features.Flags, db *database.Client,
	rdb *redis.Client, resolver *permissions.Resolver, pictures *SitePictureTrigger) {
	w := &WordPressConnect{DB: db, Redis: rdb, Flags: flags, Pictures: pictures, FrontendURL: cfg.FrontendURL}
	if resolver != nil {
		w.Perms = resolver
	}
	mountWordPressConnect(router, cfg, w)
	slog.Info("wordpress connect mounted", "authorize", wpAuthorizePath, "card", cfg.FrontendURL+"/connect",
		"kill_switch", features.WordPressConnectDisabled)
}

func mountWordPressConnect(router *gin.Engine, cfg *config.Config, w *WordPressConnect) {
	if w.Flags == nil {
		// * A surface whose switch cannot be read could not be stopped, and authorize reads it itself.
		panic("api: MountWordPressConnect needs the feature flags that carry " + features.WordPressConnectDisabled)
	}
	router.GET(wpAuthorizePath, w.HandleAuthorize)

	// * The gate first, then no-store: a gated route's 404 is the router's own, byte for byte.
	surface := router.Group("", KillSwitchGate(w.Flags, features.WordPressConnectDisabled, features.FailOpen), wpNoStore())
	// * The plugin's server calls: no browser is answered (§2.16).
	surface.POST(wpTokenPath, wpStripCORS(), w.HandleToken)
	surface.GET(wpStatusPath, wpStripCORS(), w.HandleStatus)
	surface.POST(wpRevokePath, wpStripCORS(), w.HandleRevoke)

	// * The card's two routes that read no session (S22): the request id is the capability.
	open := surface.Group(wpRequestsPath)
	open.GET("/:id/preview", w.HandlePreview)
	open.POST("/:id/cancel", RequireJSONContentType(), w.HandleCancel)

	// * The card's session routes: the consent routes' chain, BEARER ONLY (as mcp_surface.go), the team the session's.
	var marks redis.Cmdable
	if w.Redis != nil {
		marks = w.Redis
	}
	session := surface.Group(wpRequestsPath)
	session.Use(AuthMiddleware(cfg, marks), RequireAuth(), RequireBearerSession(), CSRFMiddleware(),
		RateLimitMiddleware(w.Redis, cfg, "general"))
	session.GET("/:id", ResolveTeam(w.DB), w.HandleRead)
	session.POST("/:id/approve", RequireJSONContentType(), ResolveTeam(w.DB), RequireTeam(), w.HandleApprove)
}

// wpNoStore marks every answer of the surface no-store (§2): a request, a code and a token are one person's, once.
func wpNoStore() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		c.Next()
	}
}

// wpStripCORS removes the CORS headers CORSMiddleware set: the plugin's server calls are not for browsers. A request
// that carries an Origin is refused by the handler, which knows the limit such a refusal spends.
func wpStripCORS() gin.HandlerFunc {
	return func(c *gin.Context) {
		h := c.Writer.Header()
		for _, k := range []string{"Access-Control-Allow-Origin", "Access-Control-Allow-Credentials",
			"Access-Control-Allow-Headers", "Access-Control-Allow-Methods", "Access-Control-Expose-Headers", "Access-Control-Max-Age"} {
			h.Del(k)
		}
		c.Next()
	}
}

// ---------- answers, metrics, limits ----------

const (
	wpMsgInvalid     = "The request is not valid."
	wpMsgExpired     = "This connection request has expired or was already used. Start again from your WordPress admin."
	wpMsgUnavailable = "Pulse could not answer just now. Try again in a moment."
	wpMsgLimited     = "Too many requests. Try again in a minute."
	wpMsgBrowser     = "This endpoint is not available to browsers."
	wpMsgGrant       = "The approval is not valid, has expired or was already used. Start again from WordPress."
	wpMsgCodeUsed    = "This approval was already used. Start again from WordPress."
	wpMsgToken       = "The status token is not valid."
)

// wpFail writes the surface's one error shape (§2): {"error": code, "message": a sentence}. Builders switch on the
// code and the status, never on the sentence.
func wpFail(c *gin.Context, status int, code, message string) {
	c.Header("Cache-Control", "no-store")
	c.AbortWithStatusJSON(status, gin.H{"error": code, "message": message})
}

func wpMetric(step, outcome string) {
	metrics.WordPressConnectTotal.WithLabelValues(step, outcome).Inc()
}

var errWPNoRedis = errors.New("no redis")

// wpWithin reports whether the call keyed key is inside l's window, writing nothing. A Redis that does not answer
// falls back to this replica's in-memory window, as every limiter here does: the limit still holds, per replica.
func (w *WordPressConnect) wpWithin(c *gin.Context, l *wpLimiter, key string) bool {
	k := wpLimitKey(l.name, key)
	n, err := int64(0), errWPNoRedis
	if w.Redis != nil {
		n, err = atomicIncrScript.Run(c.Request.Context(), w.Redis, []string{k}, int(l.window.Seconds())).Int64()
	}
	if err != nil {
		slog.Error("wordpress connect: rate limit store unavailable, using in-memory fallback", "limiter", l.name, "error", err)
		return memFallback.Check(k, l.limit)
	}
	return n <= int64(l.limit)
}

// wpAllow is wpWithin that answers a trip: 429 rate_limited with Retry-After, counted in the limiter's cell.
func (w *WordPressConnect) wpAllow(c *gin.Context, l *wpLimiter, key string) bool {
	if w.wpWithin(c, l, key) {
		return true
	}
	w.wpLimited(c, l)
	return false
}

func (w *WordPressConnect) wpLimited(c *gin.Context, l *wpLimiter) {
	c.Header("Retry-After", strconv.Itoa(int(l.window.Seconds())))
	wpMetric(l.step, l.tripped)
	wpFail(c, http.StatusTooManyRequests, "rate_limited", wpMsgLimited)
}

// ---------- the parked request ----------

// wpPending is a request between authorize and the card's approve or cancel: in Redis for 30 minutes, bound to
// nobody until approved.
type wpPending struct {
	// Host is the registered form when Public, else the display host (§2.1).
	Host          string    `json:"host"`
	Public        bool      `json:"public"`
	Return        string    `json:"return"`
	State         string    `json:"state"`
	CodeChallenge string    `json:"code_challenge"`
	PluginVersion string    `json:"plugin_version"`
	CreatedAt     time.Time `json:"created_at"`
}

func (p *wpPending) wpReturnHost() string {
	_, display, ok := wpCheckReturn(p.Return)
	if !ok {
		return ""
	}
	return display
}

func (p *wpPending) wpExpiresAt() string {
	return p.CreatedAt.Add(wpPendingTTL).UTC().Format(time.RFC3339)
}

// wpLoadRequest reads the request the route's :id names without spending it. It writes the answer itself when there
// is none: 404 request_expired (unknown, used or expired, one answer for all three), or 503.
func (w *WordPressConnect) wpLoadRequest(c *gin.Context, step string) (*wpPending, bool) {
	return w.wpReadRequest(c, step, false)
}

// wpSpendRequest is wpLoadRequest with GETDEL: the request is gone once this returns it.
func (w *WordPressConnect) wpSpendRequest(c *gin.Context, step string) (*wpPending, bool) {
	return w.wpReadRequest(c, step, true)
}

func (w *WordPressConnect) wpReadRequest(c *gin.Context, step string, spend bool) (*wpPending, bool) {
	id := c.Param("id")
	expired := func() {
		wpMetric(step, "request_expired")
		wpFail(c, http.StatusNotFound, "request_expired", wpMsgExpired)
	}
	if !validRequestID(id) {
		expired()
		return nil, false
	}
	if w.Redis == nil {
		wpMetric(step, "unavailable")
		wpFail(c, http.StatusServiceUnavailable, "unavailable", wpMsgUnavailable)
		return nil, false
	}
	var cmd *redis.StringCmd
	if spend {
		cmd = w.Redis.GetDel(c.Request.Context(), wpPendingKey(id))
	} else {
		cmd = w.Redis.Get(c.Request.Context(), wpPendingKey(id))
	}
	raw, err := cmd.Bytes()
	if errors.Is(err, redis.Nil) {
		expired()
		return nil, false
	}
	if err != nil {
		slog.Error("wordpress connect: reading a request failed", "step", step, "error", err)
		wpMetric(step, "unavailable")
		wpFail(c, http.StatusServiceUnavailable, "unavailable", wpMsgUnavailable)
		return nil, false
	}
	var p wpPending
	if err := json.Unmarshal(raw, &p); err != nil {
		expired()
		return nil, false
	}
	return &p, true
}

// ---------- GET /oauth/wordpress/authorize (§2.1) ----------

// HandleAuthorize checks every parameter, parks the request and sends the browser to the card. Every answer is a
// 302 to the app (S2): the card for a parked request, wordpress=invalid for any parameter that fails,
// wordpress=unavailable for the kill switch, a Redis that does not answer, or the limit.
func (w *WordPressConnect) HandleAuthorize(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.Header("Referrer-Policy", "no-referrer")
	to := func(value, outcome string) {
		wpMetric("authorize", outcome)
		c.Redirect(http.StatusFound, w.wpFrontend()+"/connect?wordpress="+value)
	}
	if killSwitchEngaged(c, w.Flags, features.WordPressConnectDisabled, features.FailOpen) {
		to("unavailable", "paused")
		return
	}
	if !w.wpWithin(c, wpLimAuthorize, ipKey(c)) {
		to("unavailable", "rate_limited")
		return
	}
	p, ok := parseWPAuthorize(c.Request.URL.RawQuery)
	if !ok {
		to("invalid", "invalid")
		return
	}
	if w.Redis == nil {
		to("unavailable", "unavailable")
		return
	}
	id, err := randomID()
	if err != nil {
		to("unavailable", "unavailable")
		return
	}
	p.CreatedAt = w.wpNow().UTC()
	raw, _ := json.Marshal(p)
	if err := w.Redis.Set(c.Request.Context(), wpPendingKey(id), raw, wpPendingTTL).Err(); err != nil {
		slog.Error("wordpress connect: parking a request failed", "error", err)
		to("unavailable", "unavailable")
		return
	}
	outcome := "ok"
	if !p.Public {
		outcome = "not_public"
	}
	to(id, outcome)
}

// parseWPAuthorize reads authorize's query by §2.1's rules. ok is false for anything that fails one: the caller
// answers wordpress=invalid and says nothing about which.
func parseWPAuthorize(rawQuery string) (wpPending, bool) {
	var p wpPending
	if len(rawQuery) > wpMaxQuery {
		return p, false
	}
	q, err := url.ParseQuery(rawQuery)
	if err != nil {
		return p, false
	}
	// * A parameter given twice fails (RFC 6749 §3.1's rule); an unknown parameter is ignored.
	if !singleValued(q, "site", "return", "state", "code_challenge", "code_challenge_method", "v") {
		return p, false
	}
	site, ret := q.Get("site"), q.Get("return")
	if len(site) < 1 || len(site) > wpMaxSite || len(ret) < 1 || len(ret) > wpMaxReturn {
		return p, false
	}
	if !wpStateRe.MatchString(q.Get("state")) || !wpChallengeRe.MatchString(q.Get("code_challenge")) ||
		q.Get("code_challenge_method") != "S256" {
		return p, false
	}
	version := q.Get("v")
	if version != "" && !wpVersionRe.MatchString(version) {
		return p, false
	}
	host, public, ok := wpSiteHost(site)
	if !ok {
		return p, false
	}
	siteCmp, ok := wpSiteComparable(site)
	if !ok {
		return p, false
	}
	retCmp, _, ok := wpCheckReturn(ret)
	if !ok || retCmp != siteCmp {
		return p, false
	}
	return wpPending{Host: host, Public: public, Return: ret, State: q.Get("state"),
		CodeChallenge: q.Get("code_challenge"), PluginVersion: version}, true
}

// wpSiteHost reads site as §2.1 says: the registered host when Pulse can register it (public), else, for a host that
// is still well formed (a single label, localhost, an internal suffix, an IP literal, a numeric last label), its
// display host (not public). Anything else is not ok. No name is resolved (S9).
func wpSiteHost(site string) (host string, public, ok bool) {
	registered, err := sitescan.SiteHost(site)
	if err == nil {
		return registered, true, true
	}
	if !errors.Is(err, sitescan.ErrNotPublic) && !errors.Is(err, sitescan.ErrNotAHost) {
		return "", false, false
	}
	raw, ok := wpRawHost(site)
	if !ok {
		return "", false, false
	}
	display, _, ok := wpHostForms(raw)
	if !ok || len(display) > 253 {
		return "", false, false
	}
	for _, r := range display {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '.' || r == '-' || r == ':' || r == '[' || r == ']') {
			return "", false, false
		}
	}
	return display, false, true
}

// wpSiteComparable is the site's host in the form the return address's host is compared with (rule 4).
func wpSiteComparable(site string) (string, bool) {
	raw, ok := wpRawHost(site)
	if !ok {
		return "", false
	}
	_, cmp, ok := wpHostForms(raw)
	return cmp, ok
}

// wpRawHost is the host of site read as sitescan.NormalizeHost reads it (a scheme is optional, http or https only),
// lower-cased and without a trailing dot, before anything else is done to it.
func wpRawHost(site string) (string, bool) {
	s := strings.TrimSpace(site)
	if s == "" || len(s) > wpMaxSite {
		return "", false
	}
	if !strings.Contains(s, "://") {
		s = "https://" + s
	}
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return "", false
	}
	h := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	return h, h != ""
}

// wpHostForms gives a host's ASCII form (lower case, an internationalised name in punycode as sitescan does, an IPv6
// literal in brackets) and its comparison form (the ASCII form without one leading "www.", sitescan.WithoutWWW; an IP
// literal in its canonical text). A name must be made of labels of a to z, 0 to 9 and hyphens.
func wpHostForms(host string) (ascii, cmp string, ok bool) {
	h := strings.TrimSuffix(strings.ToLower(host), ".")
	if h == "" {
		return "", "", false
	}
	if addr, err := netip.ParseAddr(h); err == nil {
		if addr.Zone() != "" {
			return "", "", false
		}
		if addr.Is6() {
			return "[" + addr.String() + "]", addr.String(), true
		}
		return addr.String(), addr.String(), true
	}
	a, err := idna.Lookup.ToASCII(h)
	if err != nil || a == "" || len(a) > 253 {
		return "", "", false
	}
	for _, label := range strings.Split(a, ".") {
		if label == "" || len(label) > 63 {
			return "", "", false
		}
		for _, r := range label {
			if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-') {
				return "", "", false
			}
		}
	}
	return a, sitescan.WithoutWWW(a), true
}

// wpCheckReturn checks the return address by §2.1's rules 1 to 3 (S1) and gives its host's comparison form (rule 4 is
// the caller's) and its display form, return_host: the ASCII host with its port when it has one.
//
// The address is split by hand as well as by net/url, and the two must agree: rule 2 is about the path as it is
// written (an encoded "%2e%2e" is refused, not decoded first), and a parser that read the authority differently
// from the split would be a way around rule 4.
func wpCheckReturn(ret string) (cmp, display string, ok bool) {
	var rest string
	switch {
	case strings.HasPrefix(ret, "https://"):
		rest = ret[len("https://"):]
	case strings.HasPrefix(ret, "http://"):
		rest = ret[len("http://"):]
	default:
		return "", "", false
	}
	slash := strings.IndexByte(rest, '/')
	if slash <= 0 {
		return "", "", false
	}
	authority, pathQuery := rest[:slash], rest[slash:]
	for i := 0; i < len(authority); i++ {
		if b := authority[i]; b <= 0x20 || b == 0x7f || b == '@' || b == '\\' || b == '%' || b == '?' || b == '#' {
			return "", "", false
		}
	}
	q := strings.IndexByte(pathQuery, '?')
	if q < 0 {
		return "", "", false
	}
	path, query := pathQuery[:q], pathQuery[q+1:]
	// * Rule 3: the raw query is exactly the plugin's page, which also leaves no room for a fragment.
	if query != wpReturnQuery {
		return "", "", false
	}
	// * Rule 2.
	if len(path) > wpMaxReturnPath || !strings.HasSuffix(path, wpReturnPathSuffix) ||
		strings.ContainsAny(path, `%\ `) || strings.Contains(path, "//") || strings.Contains(path, "..") {
		return "", "", false
	}
	for i := 0; i < len(path); i++ {
		if b := path[i]; b < 0x20 || b == 0x7f {
			return "", "", false
		}
	}
	// * Rule 1, read by the parser: absolute, no user part, no fragment, a host, a port that is absent or 1 to 65535.
	u, err := url.Parse(ret)
	if err != nil || u.Opaque != "" || u.User != nil || u.Fragment != "" || u.RawQuery != wpReturnQuery ||
		u.Host != authority || u.Path != path {
		return "", "", false
	}
	if strings.HasSuffix(authority, ":") {
		return "", "", false
	}
	port := u.Port()
	if port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 || port[0] == '0' {
			return "", "", false
		}
	}
	ascii, cmp, ok := wpHostForms(u.Hostname())
	if !ok {
		return "", "", false
	}
	display = ascii
	if port != "" {
		display += ":" + port
	}
	return cmp, display, true
}

// ---------- GET /api/v1/connect/wordpress/requests/:id/preview (§2.2) ----------

// HandlePreview is what the signed-out card needs, asked without credentials: the host, the return's host, whether
// the address is public, and when the request lapses. Nothing about who started it.
func (w *WordPressConnect) HandlePreview(c *gin.Context) {
	if !w.wpAllow(c, wpLimPreview, ipKey(c)) {
		return
	}
	p, ok := w.wpLoadRequest(c, "preview")
	if !ok {
		return
	}
	wpMetric("preview", "ok")
	c.JSON(http.StatusOK, gin.H{"host": p.Host, "return_host": p.wpReturnHost(), "public": p.Public, "expires_at": p.wpExpiresAt()})
}

// ---------- POST /api/v1/connect/wordpress/requests/:id/cancel (§2.5) ----------

// HandleCancel ends a request and gives the card the address to go back to, with the reason the person will read in
// WordPress. No session is read (S22): the id is the capability. A request parked as not public always answers
// not_public, whatever the body says.
func (w *WordPressConnect) HandleCancel(c *gin.Context) {
	if !w.wpAllow(c, wpLimCancel, ipKey(c)) {
		return
	}
	var body struct {
		Reason string `json:"reason"`
	}
	// * A body that does not decode reads as no reason: the reason only picks the sentence the same person reads in
	// * their own WordPress.
	_ = json.NewDecoder(http.MaxBytesReader(c.Writer, c.Request.Body, wpMaxJSONBody)).Decode(&body)
	reason := body.Reason
	if !wpCancelReasons[reason] {
		reason = "cancelled"
	}
	p, ok := w.wpSpendRequest(c, "cancel")
	if !ok {
		return
	}
	if !p.Public {
		reason = "not_public"
	}
	wpMetric("cancel", "ok")
	// * The return's raw query is exactly page=pulse-analytics (rule 3) and the values are from fixed alphabets, so
	// * the parameters are appended as they are.
	c.JSON(http.StatusOK, gin.H{"redirect": p.Return + "&pulse_error=" + reason + "&pulse_state=" + p.State})
}

// ---------- POST /oauth/wordpress/token (§2.6) ----------

// wpCode is what a code stands for: in Redis for 10 minutes, spent with GETDEL.
type wpCode struct {
	SiteID        string `json:"site_id"`
	OrgID         string `json:"org_id"`
	UserID        string `json:"user_id"`
	Host          string `json:"host"`
	Return        string `json:"return"`
	CodeChallenge string `json:"code_challenge"`
	PluginVersion string `json:"plugin_version"`
}

// HandleToken swaps a code for the site's key and a status token. Called by the WordPress server, never a browser.
func (w *WordPressConnect) HandleToken(c *gin.Context) {
	ctx := c.Request.Context()
	// * Refused before a code parses: spends the per-address limit (token_malformed), as a refusal must.
	refuse := func(code, message string) {
		if !w.wpWithin(c, wpLimTokenMalformed, ipKey(c)) {
			w.wpLimited(c, wpLimTokenMalformed)
			return
		}
		wpMetric("token", code)
		wpFail(c, http.StatusBadRequest, code, message)
	}
	fail := func(status int, code, message string) {
		wpMetric("token", code)
		wpFail(c, status, code, message)
	}
	if c.GetHeader("Origin") != "" {
		refuse("invalid_request", wpMsgBrowser)
		return
	}
	f, bad := parseOAuthForm(c)
	if bad != "" {
		refuse("invalid_request", bad)
		return
	}
	if !singleValued(f, "grant_type", "code", "code_verifier", "return") {
		refuse("invalid_request", "A field was sent more than once.")
		return
	}
	switch f.Get("grant_type") {
	case "authorization_code":
	case "":
		refuse("invalid_request", "grant_type is required.")
		return
	default:
		refuse("unsupported_grant_type", "Use grant_type authorization_code.")
		return
	}
	code := f.Get("code")
	if apikey.ParseWordPress(code, apikey.PrefixWordPressCode) != nil {
		refuse("invalid_request", "code is missing or malformed.")
		return
	}
	h := mcpDigest(code)
	if !w.wpAllow(c, wpLimToken, h) {
		return
	}
	verifier, ret := f.Get("code_verifier"), f.Get("return")
	if !validPKCEVerifier(verifier) || ret == "" || len(ret) > wpMaxReturn {
		fail(http.StatusBadRequest, "invalid_request", "code_verifier and return are required.")
		return
	}
	if w.Redis == nil {
		fail(http.StatusServiceUnavailable, "unavailable", wpMsgUnavailable)
		return
	}
	// * GETDEL BEFORE the verifier is compared (S12): a code grants exactly one verifier guess.
	raw, err := w.Redis.GetDel(ctx, wpCodeKey(h)).Bytes()
	if errors.Is(err, redis.Nil) {
		if w.wpRevokeReplayedCode(ctx, h) {
			fail(http.StatusBadRequest, "code_used", wpMsgCodeUsed)
			return
		}
		// * Neither a code nor its used-code marker: a code Pulse does not hold (never issued, expired, or burned by
		// * a wrong verifier) also spends the address's limit (S10, token_unknown), as an unknown status token does.
		// * A code Pulse holds never reaches this line, so valid swaps behind one hosting address still share none.
		if !w.wpWithin(c, wpLimTokenUnknown, ipKey(c)) {
			w.wpLimited(c, wpLimTokenUnknown)
			return
		}
		fail(http.StatusBadRequest, "invalid_grant", wpMsgGrant)
		return
	}
	if err != nil {
		slog.Error("wordpress connect: reading a code failed", "error", err)
		fail(http.StatusServiceUnavailable, "unavailable", wpMsgUnavailable)
		return
	}
	var cd wpCode
	if err := json.Unmarshal(raw, &cd); err != nil {
		fail(http.StatusBadRequest, "invalid_grant", wpMsgGrant)
		return
	}
	// * The code is bound to the challenge and to the return address, compared byte for byte.
	retOK := subtle.ConstantTimeCompare([]byte(ret), []byte(cd.Return)) == 1
	if !pkceMatches(verifier, cd.CodeChallenge) || !retOK {
		fail(http.StatusBadRequest, "invalid_grant", wpMsgGrant)
		return
	}
	// * …and to its site, which must still exist, be the code's team's, and not wait to be deleted.
	site, err := w.DB.GetSiteByID(ctx, cd.SiteID)
	if err != nil {
		slog.Error("wordpress connect: reading the code's site failed", "error", err, "site_id", cd.SiteID)
		fail(http.StatusServiceUnavailable, "unavailable", wpMsgUnavailable)
		return
	}
	if site == nil || site.DeletedAt != nil || site.OrganizationID == nil || *site.OrganizationID != cd.OrgID {
		fail(http.StatusBadRequest, "invalid_grant", wpMsgGrant)
		return
	}
	token, hash, err := apikey.GenerateWordPress(apikey.PrefixWordPressStatus)
	if err != nil {
		fail(http.StatusServiceUnavailable, "unavailable", wpMsgUnavailable)
		return
	}
	conn, replaced, err := w.DB.CreateSiteConnection(ctx, database.NewSiteConnection{
		Platform: database.SiteConnectionWordPress, SiteID: site.ID, ApprovedBy: cd.UserID, Host: cd.Host,
		PluginVersion: cd.PluginVersion, TokenHash: hash,
	}, database.MaxLiveSiteConnections)
	if err != nil {
		slog.Error("wordpress connect: storing a connection failed", "error", err, "site_id", site.ID)
		fail(http.StatusServiceUnavailable, "unavailable", wpMsgUnavailable)
		return
	}
	// * The used-code marker makes a second presentation recognisable after the code is gone, so it can end what the
	// * first one made.
	if err := w.Redis.Set(ctx, wpCodeUsedKey(h), conn.ID, wpCodeUsedTTL).Err(); err != nil {
		slog.Warn("wordpress connect: used-code marker not written", "error", err, "connection_id", conn.ID)
	}
	approver := cd.UserID
	auditSiteConnection(ctx, w.DB, cd.OrgID, &approver, "wordpress_connected",
		map[string]string{"site_id": site.ID, "domain": site.Domain, "connection_id": conn.ID})
	for _, id := range replaced {
		auditSiteConnection(ctx, w.DB, cd.OrgID, nil, "wordpress_disconnected", map[string]string{"site_id": site.ID,
			"domain": site.Domain, "connection_id": id, "reason": database.SiteConnectionRevokedReplaced})
	}
	wpMetric("token", "ok")
	c.JSON(http.StatusOK, gin.H{"connection_id": conn.ID, "site_id": site.ID, "domain": site.Domain,
		"site_key": site.SiteKey, "status_token": token})
}

// wpRevokeReplayedCode: a code presented after it was swapped ends the connection the swap made (code_replay), as the
// assistants' server does (RFC 9700 §4.2.4). It reports whether the code had been swapped.
func (w *WordPressConnect) wpRevokeReplayedCode(ctx context.Context, h string) bool {
	id, err := w.Redis.Get(ctx, wpCodeUsedKey(h)).Result()
	if err != nil || id == "" {
		return false
	}
	r, err := w.DB.RevokeSiteConnectionByID(ctx, id, database.SiteConnectionRevokedCodeReplay)
	if err != nil {
		slog.Error("wordpress connect: revoke on code replay failed", "error", err, "connection_id", id)
		return true
	}
	if r != nil {
		auditSiteConnection(ctx, w.DB, r.OrganizationID, nil, "wordpress_disconnected", map[string]string{
			"site_id": r.SiteID, "domain": r.Domain, "connection_id": r.ID, "reason": r.Reason})
	}
	return true
}

// ---------- GET /oauth/wordpress/status (§2.7) ----------

// HandleStatus answers one site's install status and nothing else (R188, S7): three fields. Every refusal is one
// 401, byte for byte (S6), and a token that does not parse or names no live connection spends the address's limit.
func (w *WordPressConnect) HandleStatus(c *gin.Context) {
	ctx := c.Request.Context()
	if c.GetHeader("Origin") != "" {
		if !w.wpWithin(c, wpLimStatusUnknown, ipKey(c)) {
			w.wpLimited(c, wpLimStatusUnknown)
			return
		}
		wpMetric("status", "invalid_request")
		wpFail(c, http.StatusBadRequest, "invalid_request", wpMsgBrowser)
		return
	}
	token, ok := bearerCredential(c)
	if !ok || apikey.ParseWordPress(token, apikey.PrefixWordPressStatus) != nil {
		w.wpRefuseStatusToken(c)
		return
	}
	hash := apikey.Hash(token)
	if !w.wpAllow(c, wpLimStatus, hex.EncodeToString(hash)) {
		return
	}
	st, err := w.DB.GetLiveSiteConnectionByTokenHash(ctx, hash)
	if errors.Is(err, database.ErrSiteConnectionNotFound) {
		w.wpRefuseStatusToken(c)
		return
	}
	if err != nil {
		slog.Error("wordpress connect: reading a connection failed", "error", err)
		wpMetric("status", "unavailable")
		wpFail(c, http.StatusServiceUnavailable, "unavailable", wpMsgUnavailable)
		return
	}
	// * last_used_at moves at most once an hour; a failed touch never fails the read.
	if _, err := w.DB.TouchSiteConnection(ctx, st.ConnectionID); err != nil {
		slog.Warn("wordpress connect: last use not recorded", "error", err, "connection_id", st.ConnectionID)
	}
	wpMetric("status", "ok")
	c.JSON(http.StatusOK, gin.H{
		"status":         database.InstallStatusAt(st.FirstEventAt, st.LastEventAt, st.QuietAfterHours, w.wpNow()),
		"first_event_at": wpInstant(st.FirstEventAt),
		"last_event_at":  wpInstant(st.LastEventAt),
	})
}

// wpRefuseStatusToken is the status route's one refusal: malformed, unknown, revoked and a site in the bin all answer
// it, byte for byte. It spends the address's limit first.
func (w *WordPressConnect) wpRefuseStatusToken(c *gin.Context) {
	if !w.wpWithin(c, wpLimStatusUnknown, ipKey(c)) {
		w.wpLimited(c, wpLimStatusUnknown)
		return
	}
	wpMetric("status", "invalid_token")
	wpFail(c, http.StatusUnauthorized, "invalid_token", wpMsgToken)
}

// wpInstant is an instant as RFC 3339 in UTC, or null.
func wpInstant(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.UTC().Format(time.RFC3339)
}

// bearerCredential is the credential of an Authorization: Bearer header (the scheme in any case, RFC 9110 §11.1).
func bearerCredential(c *gin.Context) (string, bool) {
	h := c.GetHeader("Authorization")
	if len(h) < len("Bearer ") || !strings.EqualFold(h[:len("Bearer ")], "Bearer ") {
		return "", false
	}
	tok := h[len("Bearer "):]
	return tok, tok != ""
}

// ---------- POST /oauth/wordpress/revoke (§2.8) ----------

// HandleRevoke ends the connection a status token names (reason plugin). Any well-formed token answers 200 {},
// known or not (RFC 7009's rule); a token that does not parse is 400.
func (w *WordPressConnect) HandleRevoke(c *gin.Context) {
	// * Per address, and FIRST: a refused request spends the limit like any other.
	if !w.wpAllow(c, wpLimRevoke, ipKey(c)) {
		return
	}
	if c.GetHeader("Origin") != "" {
		wpMetric("revoke", "invalid_request")
		wpFail(c, http.StatusBadRequest, "invalid_request", wpMsgBrowser)
		return
	}
	token, ok := bearerCredential(c)
	if !ok || apikey.ParseWordPress(token, apikey.PrefixWordPressStatus) != nil {
		wpMetric("revoke", "invalid_request")
		wpFail(c, http.StatusBadRequest, "invalid_request", "The token is missing or malformed.")
		return
	}
	r, err := w.DB.RevokeSiteConnectionByTokenHash(c.Request.Context(), apikey.Hash(token), database.SiteConnectionRevokedByPlugin)
	if err != nil {
		slog.Error("wordpress connect: revoke failed", "error", err)
		wpMetric("revoke", "unavailable")
		wpFail(c, http.StatusServiceUnavailable, "unavailable", wpMsgUnavailable)
		return
	}
	if r == nil {
		wpMetric("revoke", "noop")
	} else {
		auditSiteConnection(c.Request.Context(), w.DB, r.OrganizationID, nil, "wordpress_disconnected", map[string]string{
			"site_id": r.SiteID, "domain": r.Domain, "connection_id": r.ID, "reason": r.Reason})
		wpMetric("revoke", "ok")
	}
	c.JSON(http.StatusOK, gin.H{})
}

// auditSiteConnection writes a connection's row in its team's own audit log (§2.12). actor is the person for a
// connection made or ended by a person, nil otherwise. The log names the domain, as site_created does: it is the
// team's own (S11).
func auditSiteConnection(ctx context.Context, db *database.Client, orgID string, actor *string, action string, meta map[string]string) {
	if orgID == "" {
		return
	}
	if err := db.InsertAuditLog(ctx, orgID, actor, nil, action, "site", meta); err != nil {
		slog.Error("audit log write failed", "error", err, "action", action, "orgID", orgID)
	}
}
