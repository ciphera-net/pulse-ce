package config

import (
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ciphera/pulse-backend/internal/edition"
	"github.com/ciphera/pulse-backend/internal/plans"
)

// The Community Edition's configuration (an internal note, Phase 1).
//
// A Community Edition install runs with ENV=production, so it keeps every security check Cloud has (HMAC_KEY,
// ENCRYPTION_KEY, the invite-link keys, IDENTITY_HASH_SECRET, https origins, secure cookies). What it drops is only
// what belongs to Ciphera's own operations: Iris, Unleash, Ciphera ID, Dittofeed, billing, the edge spool, Warden,
// the public demo's generator and the debug routes.
//
// 🔑 ONE ADDRESS TO SET. PUBLIC_URL is the origin people open the dashboard at. The settings that default to
// Ciphera's own hosts in Cloud (the app, the frontend, the MCP issuer, CORS, the site look-up origins) default to it
// here, unless the operator set them.
//
// 🔴 A CLOUD-ONLY SETTING IS REFUSED, NOT IGNORED. Setting one on a Community Edition install is a mistake that
// would otherwise do nothing in silence (or, for the ID and Iris secrets, invite a call to a service that is not
// there), so the boot stops and names it.

// cloudOnlySettings are the environment variables that configure Ciphera's own services. Prefixes end with "_".
var cloudOnlySettings = []string{
	"IRIS_URL", "IRIS_INTERNAL_SECRET",
	"UNLEASH_URL", "UNLEASH_API_TOKEN",
	"DITTOFEED_",
	"MOLLIE_", "ODOO_", "SOS_INVOICES_", "VAT_OSS_DESTINATION_RATES", "BILLING_DUNNING_DAYS",
	"CIPHERA_ID_URL", "IDENTITY_READ_PULSE_SECRET", "INACTIVITY_ERASE_PULSE_SECRET", "REAUTH_CONSUME_PULSE_SECRET",
	"INTERNAL_SECRET_WARDEN", "INTERNAL_SECRET_ID", "INTERNAL_SECRET_DITTOFEED",
	"RELAY_URL", "RELAY_API_KEY", "RELAY_HMAC_SECRET",
	"SPOOL_",
	"CAPTCHA_SERVICE_URL",
	"WHATS_NEW_FEED_URL",
	// * The public demo's generator and the debug routes: only Cloud's wiring (cmd/server/cloud.go) reads them.
	"DEMO_SITE_GENERATOR", "ENABLE_DEBUG_LOG",
}

// paidOnlySettings are the environment variables of the paid features (email; the AI analyst; uptime, page speed and
// CDN monitoring; Search Console and Bing; growth and scheduled reports: plan, D12, §15 and the pre-launch batch of
// 10-12-2026), which the free Community Edition does not have. Prefixes end with "_". The browser runner's settings
// are not among them: the free edition uses the runner for the page picture and the install check (D15).
var paidOnlySettings = []string{
	"AI_BASE_URL", "AI_MODEL", "AI_API_KEY",
	"INFOMANIAK_AI_TOKEN", "INFOMANIAK_AI_PRODUCT_ID", "BARRY_", "ANALYST_WATCH_NOT_BEFORE",
	"UPTIME_CHECK_RETENTION_DAYS", "MONITORING_DEFAULT_MODE", "PERFORMANCE_REPORT_NOT_BEFORE", "PERFORMANCE_REPORT_MODE",
	// * Email (ruled 10-12-2026: the free edition sends none): the sender the operator connects, the ops
	// * alerts' recipients, and the start dates of the jobs that send, which the paid edition fills itself when unset
	// * (cemail.ApplyFirstStartFloors). In the free edition none of them would do anything.
	"EMAIL_PROVIDER", "EMAIL_FROM", "EMAIL_REPLY_TO", "SMTP_", "LETTERMINT_", "RESEND_API_KEY", "ALERT_EMAILS",
	"INSTALL_SILENT_NOTIFY_NOT_BEFORE", "PAGE_DECAY_WATCH_NOT_BEFORE", "REJECTED_EVENTS_NOTIFY_NOT_BEFORE",
	"WEEKLY_SUMMARY_NOT_BEFORE", "MONTHLY_SUMMARY_NOT_BEFORE", "YEARLY_SUMMARY_NOT_BEFORE", "DAILY_SUMMARY_NOT_BEFORE",
	"SITE_MOMENTS_NOT_BEFORE",
	// * Search Console's Google client. Bing takes its key in the dashboard, and the GA4 import has a client of its own
	// * (GA4_GOOGLE_CLIENT_ID), which the free edition keeps.
	"GOOGLE_CLIENT_ID", "GOOGLE_CLIENT_SECRET",
}

// 🔑 ANALYTICS LIVE IN CLICKHOUSE FROM THE FIRST EVENT. Cloud moved its analytics from Postgres to ClickHouse
// behind the switches below (the ingest cut, 12-10-2026) and runs with all of them at their post-cut value. A
// Community Edition install has no Postgres history to move, so it has the post-cut state and no switch to leave
// it: unset, each parses to production's value (editionDefault, ParseIngestTarget, ParseCHReadMode), and a set one
// stops the boot, so an operator never needs Cloud's 30-odd migration settings.

// communityFixedSettings are Cloud's switches for moving analytics to ClickHouse, and the workers the move settled.
// Prefixes end with "_" (every CH_READ_<SURFACE>, and the shadow mode's sample rate).
var communityFixedSettings = []string{
	"INGEST_TARGET", "INGEST_SHADOW", "INGEST_ENGAGEMENT", "INGEST_DRIFT_SINCE", "CH_ENGAGEMENT_READ",
	"DASHBOARD_ENGINE", "DASHBOARD_ENGINE_SITES", "TODAY_SINGLE_PASS",
	"CH_READS", "CH_READ_", "CH_IMPORT_MIRROR", "ROLLUP_WRITER_ENABLED", "CERBERUS_HOLDS_VISIBILITY",
}

// refuseCommunityFixedSettings stops a Community Edition binary that was given one of Cloud's migration switches.
// Load and LoadDatabase call it first, so the refusal names the setting before any check of the cut would.
func refuseCommunityFixedSettings() error {
	if !edition.IsCommunity() {
		return nil
	}
	if set := setSettings(os.Environ(), communityFixedSettings); len(set) > 0 {
		return fmt.Errorf("FATAL: remove %s: Cloud's switches for moving its analytics to ClickHouse. The Community "+
			"Edition keeps its analytics in ClickHouse from the first event and sets them itself", strings.Join(set, ", "))
	}
	return nil
}

// editionDefault is what an unset setting means: cloud in Cloud, community in the Community Edition.
func editionDefault(cloud, community string) string {
	if edition.IsCommunity() {
		return community
	}
	return cloud
}

// editionDuration is editionDefault for a duration.
func editionDuration(cloud, community time.Duration) time.Duration {
	if edition.IsCommunity() {
		return community
	}
	return cloud
}

// oneClickHouseLogin is one of the server's ClickHouse login pairs (the writer's, the ingest lanes'). In the Community
// Edition an unset pair is CLICKHOUSE_USERNAME's, so an install runs on ONE login that holds every right (plan §20,
// item 3), and an operator who wants Cloud's split still sets each pair. Cloud keeps its logins apart, each with its
// own grants and per-user memory budget (cmd/server/ingest_identity.go): there an unset pair stays unset.
func oneClickHouseLogin(user, password, mainUser, mainPassword string) (string, string) {
	if edition.IsCommunity() && user == "" && password == "" {
		return mainUser, mainPassword
	}
	return user, password
}

// defaultTrustedProxies are the networks a Community Edition install trusts to forward the visitor's address when
// TRUSTED_PROXIES is unset: loopback and the private ranges, where the compose file's reverse proxy runs.
var defaultTrustedProxies = []string{
	"127.0.0.0/8", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "::1/128", "fc00::/7",
}

// applyCommunity sets and checks the Community Edition's configuration. It does nothing in Cloud.
func applyCommunity(cfg *Config) error {
	if !edition.IsCommunity() {
		return nil
	}
	if set := setSettings(os.Environ(), cloudOnlySettings); len(set) > 0 {
		return fmt.Errorf("FATAL: %s configure Ciphera's own services and do nothing in the Community Edition; "+
			"remove them", strings.Join(set, ", "))
	}
	if set := setSettings(os.Environ(), paidOnlySettings); len(set) > 0 && !edition.PaidFeatures {
		return fmt.Errorf("FATAL: %s configure features of the paid self-hosted edition (email, the AI analyst, uptime "+
			"and page speed monitoring, the CDN, Search Console and Bing, growth and scheduled reports), which this free "+
			"edition does not have; remove them", strings.Join(set, ", "))
	}

	publicURL := strings.TrimRight(strings.TrimSpace(os.Getenv("PUBLIC_URL")), "/")
	if publicURL == "" {
		return fmt.Errorf("FATAL: PUBLIC_URL is required in the Community Edition: the address people open the " +
			"dashboard at, such as https://analytics.example.com")
	}
	if err := validateBareOrigin(publicURL, cfg.Env); err != nil {
		return fmt.Errorf("FATAL: PUBLIC_URL is unusable: %w", err)
	}
	cfg.PublicURL = publicURL
	cfg.Telemetry = true
	switch v := strings.ToLower(strings.TrimSpace(os.Getenv("PULSE_TELEMETRY"))); v {
	case "", "on", "true", "1", "yes":
	case "off", "false", "0", "no":
		cfg.Telemetry = false
	default:
		return fmt.Errorf("FATAL: PULSE_TELEMETRY must be on or off, got %q", v)
	}
	cfg.PingURL = strings.TrimSpace(os.Getenv("PULSE_PING_URL"))
	if cfg.PingURL != "" {
		if u, err := url.Parse(cfg.PingURL); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			return fmt.Errorf("FATAL: PULSE_PING_URL must be an http or https address, got %q", cfg.PingURL)
		}
	}
	if v := strings.TrimSpace(os.Getenv("ALLOW_SIGNUP")); v != "" {
		allow, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("FATAL: ALLOW_SIGNUP must be true or false, got %q", v)
		}
		cfg.AllowSignup = allow
	}
	// * The first account's code (review F1, an internal note). It travels in
	// * an address (/login?code=…), so it is letters, digits, - and _ only, and a short one is refused: it is all that
	// * stands between a new server and whoever finds its name first. An error never prints the value.
	if v := strings.TrimSpace(os.Getenv("SETUP_CODE")); v != "" {
		if !validSetupCode(v) {
			return fmt.Errorf("FATAL: SETUP_CODE must be 16 to 128 characters, each a letter, a digit, - or _ " +
				"(setup.sh writes one)")
		}
		cfg.SetupCode = v
	}

	unlessSet := func(name string, dst *string, value string) {
		if _, ok := os.LookupEnv(name); !ok {
			*dst = value
		}
	}
	unlessSet("PULSE_APP_URL", &cfg.PulseAppURL, publicURL)
	unlessSet("FRONTEND_URL", &cfg.FrontendURL, publicURL)
	unlessSet("MCP_PUBLIC_BASE_URL", &cfg.MCPPublicBaseURL, publicURL)
	unlessSet("CORS_ORIGIN", &cfg.CORSOrigin, publicURL)
	unlessSet("SITE_LOOKUP_ORIGINS", &cfg.SiteLookupOrigins, publicURL)

	// * Cloud defaults that name Ciphera's services. Nothing may point at them, so they are emptied whatever the
	// * default was: an empty CIPHERA_ID_URL is what leaves the identity client unconfigured.
	cfg.CipheraIDURL = ""
	cfg.CaptchaServiceURL = ""
	cfg.WhatsNewFeedURL = ""

	if v := strings.TrimSpace(os.Getenv("SESSION_VERIFY")); v != "" && !strings.EqualFold(v, "local") {
		return fmt.Errorf("FATAL: SESSION_VERIFY must be \"local\" in the Community Edition, got %q: there is no "+
			"Ciphera ID to introspect against", v)
	}

	switch v := strings.TrimSpace(os.Getenv("DASHBOARD_INTERNAL_URL")); {
	case v == "":
		cfg.DashboardInternalURL = "http://127.0.0.1:3000"
	case strings.EqualFold(v, "off"):
		cfg.DashboardInternalURL = ""
	default:
		u, err := url.Parse(v)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || strings.Trim(u.Path, "/") != "" ||
			u.RawQuery != "" || u.User != nil {
			return fmt.Errorf("FATAL: DASHBOARD_INTERNAL_URL must be an origin such as http://127.0.0.1:3000, or off, got %q", v)
		}
		cfg.DashboardInternalURL = strings.TrimRight(v, "/")
	}

	proxies, err := parseTrustedProxies(os.Getenv("TRUSTED_PROXIES"))
	if err != nil {
		return fmt.Errorf("FATAL: TRUSTED_PROXIES is unusable: %w", err)
	}
	cfg.TrustedProxies = proxies

	if err := applyCommunitySecretKey(cfg); err != nil {
		return err
	}
	if err := applyCommunityAI(cfg); err != nil {
		return err
	}
	if err := applyCommunityMail(cfg); err != nil {
		return err
	}
	return checkCommunityRetention()
}

// secretKeySalt is the HKDF salt of every key derived from SECRET_KEY. 🔴 It and each key's label (its setting's name,
// communityKeys) are part of every install's keys: changing either changes them all, which signs everyone out, makes
// every stored secret unreadable (two-step codes, connected imports) and re-counts the day's visitors.
// TestCommunitySecretKeyKnownAnswer pins them.
const secretKeySalt = "pulse-ce/SECRET_KEY/v1"

// communityKeys are the keys a Community Edition server needs, and how each is set from its 32 derived bytes when the
// operator does not set it directly: the four text keys in the form each setting takes (ENCRYPTION_KEY is 32
// characters, used as the AES-256 key's bytes), the two invite-link keys as the raw bytes their settings decode to.
var communityKeys = []struct {
	name string
	set  func(cfg *Config, key []byte)
}{
	{"JWT_SECRET", func(cfg *Config, key []byte) { cfg.JWTSecret = hex.EncodeToString(key) }},
	{"HMAC_KEY", func(cfg *Config, key []byte) { cfg.HMACKey = hex.EncodeToString(key) }},
	{"ENCRYPTION_KEY", func(cfg *Config, key []byte) { cfg.EncryptionKey = base64.RawURLEncoding.EncodeToString(key[:24]) }},
	{"IDENTITY_HASH_SECRET", func(cfg *Config, key []byte) { cfg.IdentityHashSecret = hex.EncodeToString(key) }},
	{"INVITE_LINK_HMAC_KEY", func(cfg *Config, key []byte) { cfg.InviteLinkHMACKey = key }},
	{"INVITE_LINK_ENCRYPTION_KEY", func(cfg *Config, key []byte) { cfg.InviteLinkEncryptionKey = key }},
}

// applyCommunitySecretKey derives each key the operator did not set from SECRET_KEY (plan §20, item 5), so an install
// generates ONE secret: a one-click template fills one generated value, setup.sh writes one. Each key is HKDF-SHA256
// of SECRET_KEY under secretKeySalt with the key's setting name as the label, so the keys are unrelated to one
// another, and a key set on its own (JWT_SECRET=...) still wins. Without SECRET_KEY, an install outside development
// sets all six keys itself, or it does not start.
func applyCommunitySecretKey(cfg *Config) error {
	secret := os.Getenv("SECRET_KEY")
	if secret != "" && len(secret) < 32 {
		return fmt.Errorf("FATAL: SECRET_KEY must be at least 32 characters, got %d (openssl rand -base64 48 makes one)",
			len(secret))
	}
	var missing []string
	for _, k := range communityKeys {
		if os.Getenv(k.name) != "" {
			continue
		}
		if secret == "" {
			missing = append(missing, k.name)
			continue
		}
		key, err := hkdf.Key(sha256.New, []byte(secret), []byte(secretKeySalt), k.name, 32)
		if err != nil {
			return fmt.Errorf("FATAL: deriving %s from SECRET_KEY: %w", k.name, err)
		}
		k.set(cfg, key)
		cfg.DerivedKeys = append(cfg.DerivedKeys, k.name)
	}
	if len(missing) > 0 && cfg.Env != "development" {
		return fmt.Errorf("FATAL: SECRET_KEY is required: one long random value (at least 32 characters; openssl rand "+
			"-base64 48 makes one) that the server derives its keys from. Without it, set each key yourself: %s "+
			"is missing", strings.Join(missing, ", "))
	}
	return nil
}

// applyCommunityAI reads the paid self-hosted edition's AI model (the free edition refuses these settings first,
// paidOnlySettings): AI_BASE_URL (an OpenAI-compatible API's base, such as
// https://api.mistral.ai/v1 or http://ollama:11434/v1), AI_MODEL (required with it) and AI_API_KEY (optional: a local
// server may take none). Unset, Analyst is off. Cloud's fallback and evaluation models name Infomaniak's models, so
// they apply only when the operator sets them.
func applyCommunityAI(cfg *Config) error {
	if _, set := os.LookupEnv("BARRY_FALLBACK_MODEL"); !set {
		cfg.BarryFallbackModel = ""
	}
	if _, set := os.LookupEnv("BARRY_EVAL_MODELS"); !set {
		cfg.BarryEvalModels = nil
	}
	base := strings.TrimRight(strings.TrimSpace(os.Getenv("AI_BASE_URL")), "/")
	model := strings.TrimSpace(os.Getenv("AI_MODEL"))
	if base == "" {
		if model != "" || os.Getenv("AI_API_KEY") != "" {
			return fmt.Errorf("FATAL: AI_MODEL and AI_API_KEY need AI_BASE_URL, the address of an OpenAI-compatible API")
		}
		return nil
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
		return fmt.Errorf("FATAL: AI_BASE_URL must be an http or https address, such as https://api.mistral.ai/v1, got %q", base)
	}
	if model == "" {
		return fmt.Errorf("FATAL: AI_BASE_URL is set but AI_MODEL is not: name the model to ask, such as mistral-small-latest")
	}
	cfg.AICompletionsURL = base + "/chat/completions"
	cfg.AIAPIKey = os.Getenv("AI_API_KEY")
	cfg.BarryModel = model
	return nil
}

// checkCommunityRetention refuses a bad RETENTION_MONTHS at boot, in every binary of the Community Edition: the
// server and migrate (Load) and the day-state builder and tools (LoadDatabase) all apply retention through plans.
func checkCommunityRetention() error {
	if !edition.IsCommunity() {
		return nil
	}
	if _, err := plans.CommunityRetentionMonths(); err != nil {
		return fmt.Errorf("FATAL: %w", err)
	}
	return nil
}

// validSetupCode accepts 16 to 128 characters of [A-Za-z0-9_-], which an address carries as they are.
func validSetupCode(s string) bool {
	if len(s) < 16 || len(s) > 128 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// setSettings returns, sorted, the settings of list present in environ with a non-empty value. An entry ending in
// "_" is a prefix; any other must match a name exactly.
func setSettings(environ, list []string) []string {
	var set []string
	for _, kv := range environ {
		name, value, ok := strings.Cut(kv, "=")
		if !ok || strings.TrimSpace(value) == "" {
			continue
		}
		for _, s := range list {
			if name == s || (strings.HasSuffix(s, "_") && strings.HasPrefix(name, s)) {
				set = append(set, name)
				break
			}
		}
	}
	sort.Strings(set)
	return set
}

// parseTrustedProxies reads a comma-separated list of networks (or single addresses). Empty means the defaults.
func parseTrustedProxies(raw string) ([]string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return append([]string(nil), defaultTrustedProxies...), nil
	}
	var out []string
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if p, err := netip.ParsePrefix(part); err == nil {
			out = append(out, p.Masked().String())
			continue
		}
		if a, err := netip.ParseAddr(part); err == nil {
			out = append(out, netip.PrefixFrom(a, a.BitLen()).String())
			continue
		}
		return nil, fmt.Errorf("%q is not a network or an address", part)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("it names no network")
	}
	return out, nil
}
