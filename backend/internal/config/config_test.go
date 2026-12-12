package config

import (
	"encoding/base64"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// TestMain sets process-wide, valid defaults for INVITE_LINK_HMAC_KEY /
// INVITE_LINK_ENCRYPTION_KEY (PULSE-92 §5) before any test in this package
// runs. They are REQUIRED unconditionally since PULSE-94 Phase 7 — Pulse has
// been the sole writer of team membership since Phase 5, so every
// invite-link write route is live from boot — and os.Setenv here (not
// t.Setenv, which needs a live *testing.T) gives every test in this package
// a working boot by default. TestLoad_InviteLinkKeys, which exercises this
// rule directly, overrides them per case with t.Setenv, whose cleanup
// restores exactly these values. ENCRYPTION_KEY is the same kind of default:
// production and staging require a 32-byte one (analytics import is always
// on), and TestLoad_ImportEncryptionKey overrides it per case. So is GA4's own
// Google client, which production and staging require (its routes are a beta in
// Unleash); TestLoad_GA4Client overrides it per case.
func TestMain(m *testing.M) {
	os.Setenv("INVITE_LINK_HMAC_KEY", validKey32(0xAA))
	os.Setenv("INVITE_LINK_ENCRYPTION_KEY", validKey32(0xBB))
	os.Setenv("ENCRYPTION_KEY", "0123456789abcdef0123456789abcdef")
	os.Setenv("GA4_GOOGLE_CLIENT_ID", "test-ga4-client-id")
	os.Setenv("GA4_GOOGLE_CLIENT_SECRET", "test-ga4-client-secret")
	os.Exit(m.Run())
}

func TestLoad_Defaults(t *testing.T) {
	// * Clear all env vars that Load() reads to test defaults
	envVars := []string{
		"PORT", "ENV", "DATABASE_URL", "JWT_SECRET", "CORS_ORIGIN",
		"RATE_LIMIT_REQUESTS_PER_MINUTE", "CAPTCHA_SERVICE_URL", "REDIS_URL",
		"FRONTEND_URL", "INTERNAL_SECRET_WARDEN", "ENABLE_DEBUG_LOG",
		"PULSE_APP_URL", "MOLLIE_WEBHOOK_BASE_URL", "PULSE_ADMIN_EMAILS", "ALERT_EMAILS", "BARRY_MODEL",
	}
	for _, key := range envVars {
		t.Setenv(key, "")
		os.Unsetenv(key)
	}

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}

	tests := []struct {
		name string
		got  string
		want string
	}{
		{"Port", cfg.Port, "8082"},
		{"Env", cfg.Env, "development"},
		{"DatabaseURL", cfg.DatabaseURL, ""},
		// * JWTSecret is now a random value per process — tested separately below
		{"CORSOrigin", cfg.CORSOrigin, "http://localhost:3000,https://pulse.ciphera.net"},
		{"CaptchaServiceURL", cfg.CaptchaServiceURL, "http://localhost:8083/api/v1"},
		{"RedisURL", cfg.RedisURL, "redis://localhost:6379/0"},
		{"FrontendURL", cfg.FrontendURL, "http://localhost:3000"},
		{"InternalSecretWarden", cfg.InternalSecretWarden, ""},
		{"PulseAppURL", cfg.PulseAppURL, "https://pulse.ciphera.net"},
		{"MollieWebhookBaseURL", cfg.MollieWebhookBaseURL, ""},
		// * Round 7's choice (an internal note): every team's questions go
		// * to it unless BARRY_MODEL says otherwise.
		{"BarryModel", cfg.BarryModel, "moonshotai/Kimi-K2.6"},
	}
	for _, tt := range tests {
		if tt.got != tt.want {
			t.Errorf("%s: got %q, want %q", tt.name, tt.got, tt.want)
		}
	}

	// * JWTSecret should be a non-empty random string when JWT_SECRET env is unset
	if cfg.JWTSecret == "" {
		t.Error("JWTSecret: should not be empty in development")
	}
	if cfg.JWTSecret == "super-secret-key-change-me" {
		t.Error("JWTSecret: should no longer use the well-known static default")
	}
	if len(cfg.JWTSecret) < 32 {
		t.Errorf("JWTSecret: random default should be at least 32 chars, got %d", len(cfg.JWTSecret))
	}

	if cfg.RateLimitRequestsPerMin != 1000 {
		t.Errorf("RateLimitRequestsPerMin: got %d, want 1000", cfg.RateLimitRequestsPerMin)
	}
	if cfg.EnableDebugLog {
		t.Errorf("EnableDebugLog: got true, want false")
	}
}

func TestLoad_EnvOverrides(t *testing.T) {
	t.Setenv("PORT", "9090")
	t.Setenv("ENV", "staging")
	// R1's boot contract covers staging too — the pipeline must not be
	// silently off on the environment that exists to rehearse production.
	t.Setenv("IRIS_URL", "http://iris-api-staging.internal.invalid")
	t.Setenv("IRIS_INTERNAL_SECRET", "an-iris-secret")
	// OPS-27: production and staging require the Unleash pair too.
	t.Setenv("UNLEASH_URL", "http://unleash.internal.invalid:4242/api")
	t.Setenv("UNLEASH_API_TOKEN", "default:production.test-token")
	t.Setenv("DATABASE_URL", "postgres://localhost/test")
	t.Setenv("JWT_SECRET", "my-secret")
	t.Setenv("RATE_LIMIT_REQUESTS_PER_MINUTE", "500")
	t.Setenv("ENABLE_DEBUG_LOG", "true")
	t.Setenv("INTERNAL_SECRET_WARDEN", "warden-internal-s3cret-warden-internal-s3cret")
	// * Required outside development — see TestLoad_RequiresHMACKeyOutsideDevelopment.
	t.Setenv("HMAC_KEY", "test-hmac-key")
	// * The MCP surface is always mounted, so its origin is required outside development.
	t.Setenv("MCP_PUBLIC_BASE_URL", "https://pulse-api-staging.ciphera.net")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}

	if cfg.Port != "9090" {
		t.Errorf("Port: got %q, want %q", cfg.Port, "9090")
	}
	if cfg.Env != "staging" {
		t.Errorf("Env: got %q, want %q", cfg.Env, "staging")
	}
	if cfg.DatabaseURL != "postgres://localhost/test" {
		t.Errorf("DatabaseURL: got %q", cfg.DatabaseURL)
	}
	if cfg.JWTSecret != "my-secret" {
		t.Errorf("JWTSecret: got %q", cfg.JWTSecret)
	}
	if cfg.RateLimitRequestsPerMin != 500 {
		t.Errorf("RateLimitRequestsPerMin: got %d, want 500", cfg.RateLimitRequestsPerMin)
	}
	if !cfg.EnableDebugLog {
		t.Errorf("EnableDebugLog: got false, want true")
	}
	if cfg.InternalSecretWarden != "warden-internal-s3cret-warden-internal-s3cret" {
		t.Errorf("InternalSecretWarden: got %q", cfg.InternalSecretWarden)
	}
}

func TestLoad_EnableDebugLog_AcceptsOneFlag(t *testing.T) {
	t.Setenv("ENABLE_DEBUG_LOG", "1")
	t.Setenv("JWT_SECRET", "safe-secret")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}

	if !cfg.EnableDebugLog {
		t.Errorf("EnableDebugLog with '1': got false, want true")
	}
}

func TestLoad_ProductionJWTCheck(t *testing.T) {
	t.Setenv("ENV", "production")
	// * Leave JWT_SECRET unset so it uses the insecure default
	os.Unsetenv("JWT_SECRET")

	_, err := Load()
	if err == nil {
		t.Fatal("Load() should return error for default JWT_SECRET in production")
	}
}

func TestLoad_ProductionWithSecureJWT(t *testing.T) {
	t.Setenv("ENV", "production")
	t.Setenv("JWT_SECRET", "a-secure-production-secret")
	// R1's boot contract: production requires the Iris producer pair.
	t.Setenv("IRIS_URL", "http://iris-api.internal.invalid")
	t.Setenv("IRIS_INTERNAL_SECRET", "an-iris-secret")
	// OPS-27: production and staging require the Unleash pair too.
	t.Setenv("UNLEASH_URL", "http://unleash.internal.invalid:4242/api")
	t.Setenv("UNLEASH_API_TOKEN", "default:production.test-token")
	// * Required outside development — see TestLoad_RequiresHMACKeyOutsideDevelopment.
	t.Setenv("HMAC_KEY", "test-hmac-key")
	t.Setenv("MCP_PUBLIC_BASE_URL", "https://pulse-api.ciphera.net")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	if cfg.JWTSecret != "a-secure-production-secret" {
		t.Errorf("JWTSecret: got %q", cfg.JWTSecret)
	}
}

func TestGetEnvInt_ValidNumber(t *testing.T) {
	t.Setenv("TEST_INT_VAR", "42")
	got := getEnvInt("TEST_INT_VAR", 0)
	if got != 42 {
		t.Errorf("getEnvInt: got %d, want 42", got)
	}
}

func TestGetEnvInt_InvalidNumber_ReturnsDefault(t *testing.T) {
	t.Setenv("TEST_INT_VAR", "not-a-number")
	got := getEnvInt("TEST_INT_VAR", 99)
	if got != 99 {
		t.Errorf("getEnvInt: got %d, want 99", got)
	}
}

func TestGetEnvInt_Unset_ReturnsDefault(t *testing.T) {
	os.Unsetenv("TEST_INT_VAR_UNSET")
	got := getEnvInt("TEST_INT_VAR_UNSET", 77)
	if got != 77 {
		t.Errorf("getEnvInt: got %d, want 77", got)
	}
}

func TestGetEnv_Unset_ReturnsDefault(t *testing.T) {
	os.Unsetenv("TEST_STR_VAR_UNSET")
	got := getEnv("TEST_STR_VAR_UNSET", "fallback")
	if got != "fallback" {
		t.Errorf("getEnv: got %q, want %q", got, "fallback")
	}
}

func TestGetEnv_Set_ReturnsValue(t *testing.T) {
	t.Setenv("TEST_STR_VAR", "hello")
	got := getEnv("TEST_STR_VAR", "fallback")
	if got != "hello" {
		t.Errorf("getEnv: got %q, want %q", got, "hello")
	}
}

// * Without HMAC_KEY, privacy.HashIdentifier silently degrades to plain SHA-256 —
// * reversible across the whole IPv4 space — while the service keeps serving traffic
// * and claiming pseudonymization. A missing key has to stop the process, so this is
// * asserted at every environment rather than only the one we happen to deploy.
func TestLoad_RequiresHMACKeyOutsideDevelopment(t *testing.T) {
	cases := []struct {
		env       string
		hmacKey   string
		wantError bool
	}{
		{"production", "", true},
		{"staging", "", true},
		{"production", "a-real-key", false},
		{"staging", "a-real-key", false},
		// * Development is allowed to run without it so a fresh clone starts.
		{"development", "", false},
		{"development", "a-real-key", false},
	}

	t.Setenv("IRIS_URL", "http://iris-api.internal.invalid")
	t.Setenv("IRIS_INTERNAL_SECRET", "an-iris-secret")
	// OPS-27: production and staging require the Unleash pair too.
	t.Setenv("UNLEASH_URL", "http://unleash.internal.invalid:4242/api")
	t.Setenv("UNLEASH_API_TOKEN", "default:production.test-token")
	t.Setenv("MCP_PUBLIC_BASE_URL", "https://pulse-api.ciphera.net")
	for _, tc := range cases {
		name := tc.env + "/key=" + map[bool]string{true: "set", false: "unset"}[tc.hmacKey != ""]
		t.Run(name, func(t *testing.T) {
			t.Setenv("ENV", tc.env)
			t.Setenv("HMAC_KEY", tc.hmacKey)
			// * JWT_SECRET is validated first; set it so we isolate the HMAC_KEY rule.
			t.Setenv("JWT_SECRET", "test-jwt-secret")

			_, err := Load()
			if tc.wantError && err == nil {
				t.Errorf("ENV=%s with HMAC_KEY=%q: expected Load() to fail, got nil", tc.env, tc.hmacKey)
			}
			if !tc.wantError && err != nil {
				t.Errorf("ENV=%s with HMAC_KEY=%q: expected Load() to succeed, got %v", tc.env, tc.hmacKey, err)
			}
		})
	}
}

// * The MCP resource origin becomes the OAuth issuer (M3), so it is identity:
// * without an explicit, bare https origin nothing boots outside development, and
// * nothing may fall back to production's origin. The surface is always mounted (its
// * kill switch is an Unleash flag, not an environment variable), so the check does not
// * depend on any switch.
func TestLoad_MCPPublicBaseURL(t *testing.T) {
	base := func(t *testing.T, env string) {
		t.Setenv("ENV", env)
		t.Setenv("JWT_SECRET", "a-secure-production-secret")
		t.Setenv("IRIS_URL", "http://iris-api.internal.invalid")
		t.Setenv("IRIS_INTERNAL_SECRET", "an-iris-secret")
		// OPS-27: production and staging require the Unleash pair too.
		t.Setenv("UNLEASH_URL", "http://unleash.internal.invalid:4242/api")
		t.Setenv("UNLEASH_API_TOKEN", "default:production.test-token")
		t.Setenv("HMAC_KEY", "test-hmac-key")
	}
	for _, tc := range []struct {
		env, url string
		ok       bool
		want     string
	}{
		{"staging", "", false, ""},
		{"production", "", false, ""},
		{"staging", "https://pulse-api-staging.ciphera.net", true, "https://pulse-api-staging.ciphera.net"},
		{"staging", "https://pulse-api-staging.ciphera.net/", true, "https://pulse-api-staging.ciphera.net"},
		{"production", "http://pulse-api.ciphera.net", false, ""},
		{"production", "https://pulse-api.ciphera.net/mcp", false, ""},
		{"production", "https://user:pw@pulse-api.ciphera.net", false, ""},
		{"production", "https://pulse-api.ciphera.net?x=1", false, ""},
		{"development", "", true, "http://localhost:8082"},
		// * Development may name its own origin, over http, but it is still validated.
		{"development", "http://localhost:9999", true, "http://localhost:9999"},
		{"development", "ftp://localhost", false, ""},
		{"development", "http://localhost:9999/mcp", false, ""},
		// * ENV unset is development: the migrate init container runs that way, with no
		// * MCP_PUBLIC_BASE_URL, and must keep booting.
		{"", "", true, "http://localhost:8082"},
	} {
		t.Run(tc.env+" "+tc.url, func(t *testing.T) {
			base(t, tc.env)
			t.Setenv("MCP_PUBLIC_BASE_URL", tc.url)
			cfg, err := Load()
			if tc.ok != (err == nil) {
				t.Fatalf("ok=%v, err=%v", tc.ok, err)
			}
			if tc.ok && cfg.MCPPublicBaseURL != tc.want {
				t.Errorf("MCPPublicBaseURL = %q, want %q", cfg.MCPPublicBaseURL, tc.want)
			}
		})
	}

	// * The retired MCP_ENABLED switch is read by nothing: a pod that still carries it, set either
	// * way, neither skips the origin check nor changes what it accepts.
	for _, v := range []string{"false", "0", "true"} {
		base(t, "production")
		t.Setenv("MCP_ENABLED", v)
		t.Setenv("MCP_PUBLIC_BASE_URL", "")
		if _, err := Load(); err == nil {
			t.Fatalf("production booted without MCP_PUBLIC_BASE_URL with MCP_ENABLED=%s", v)
		}
		t.Setenv("MCP_PUBLIC_BASE_URL", "https://pulse-api.ciphera.net")
		if _, err := Load(); err != nil {
			t.Fatalf("production did not boot with a valid origin and MCP_ENABLED=%s: %v", v, err)
		}
	}
}

// * The Mollie webhook base is optional: unset, it falls back to PULSE_APP_URL, which is how production
// * runs, so every environment must boot without it. A value is put in front of the webhook path and
// * stored by Mollie on every payment and subscription created afterwards, so one that is not a bare
// * https origin (http only in development) must not boot.
func TestLoad_MollieWebhookBaseURL(t *testing.T) {
	base := func(t *testing.T, env string) {
		t.Setenv("ENV", env)
		t.Setenv("JWT_SECRET", "a-secure-production-secret")
		t.Setenv("IRIS_URL", "http://iris-api.internal.invalid")
		t.Setenv("IRIS_INTERNAL_SECRET", "an-iris-secret")
		// OPS-27: production and staging require the Unleash pair too.
		t.Setenv("UNLEASH_URL", "http://unleash.internal.invalid:4242/api")
		t.Setenv("UNLEASH_API_TOKEN", "default:production.test-token")
		t.Setenv("HMAC_KEY", "test-hmac-key")
		// * Required outside development and checked before the Mollie base, so a refusal below can
		// * only be the Mollie base's.
		t.Setenv("MCP_PUBLIC_BASE_URL", "https://pulse-api.ciphera.net")
	}
	for _, tc := range []struct {
		env, url string
		ok       bool
		want     string
	}{
		{"development", "", true, ""},
		{"staging", "", true, ""},
		{"production", "", true, ""},
		{"staging", "https://pulse-api-staging.ciphera.net", true, "https://pulse-api-staging.ciphera.net"},
		{"staging", "https://pulse-api-staging.ciphera.net/", true, "https://pulse-api-staging.ciphera.net"},
		{"production", "http://pulse-api.ciphera.net", false, ""},
		{"production", "https://pulse-api.ciphera.net/api/webhooks/mollie", false, ""},
		{"production", "https://pulse-api.ciphera.net?x=1", false, ""},
		{"production", "https://user:pw@pulse-api.ciphera.net", false, ""},
		// * No scheme is no origin: the value would be put in front of the path as it stands.
		{"production", "pulse-api.ciphera.net", false, ""},
		// * Development may name its own origin, over http, but it is still validated.
		{"development", "http://localhost:9999", true, "http://localhost:9999"},
		{"development", "ftp://localhost", false, ""},
		{"development", "http://localhost:9999/hooks", false, ""},
		// * ENV unset is development: the migrate init container runs that way.
		{"", "", true, ""},
	} {
		t.Run(tc.env+" "+tc.url, func(t *testing.T) {
			base(t, tc.env)
			t.Setenv("MOLLIE_WEBHOOK_BASE_URL", tc.url)
			cfg, err := Load()
			if tc.ok != (err == nil) {
				t.Fatalf("ok=%v, err=%v", tc.ok, err)
			}
			if !tc.ok {
				// * Refused by the Mollie base itself, not by anything else Load() requires.
				if !strings.Contains(err.Error(), "MOLLIE_WEBHOOK_BASE_URL is unusable") {
					t.Errorf("err = %v, want it to name MOLLIE_WEBHOOK_BASE_URL", err)
				}
				return
			}
			if cfg.MollieWebhookBaseURL != tc.want {
				t.Errorf("MollieWebhookBaseURL = %q, want %q", cfg.MollieWebhookBaseURL, tc.want)
			}
		})
	}
}

// * MollieWebhookURL is the URL every Mollie create call hands over. Unset, it is exactly what the call
// * sites used to build inline (PULSE_APP_URL as written, then the path), so production's URL does not
// * move by a byte; set, the base replaces PULSE_APP_URL's and nothing else changes.
func TestMollieWebhookURL(t *testing.T) {
	for _, tc := range []struct {
		name, base, app, want string
	}{
		{"unset follows PULSE_APP_URL", "", "https://app.pulse.example.test", "https://app.pulse.example.test/api/webhooks/mollie"},
		{"unset with the default PULSE_APP_URL", "", "https://pulse.ciphera.net", "https://pulse.ciphera.net/api/webhooks/mollie"},
		{"set replaces PULSE_APP_URL", "https://hooks.pulse.example.test", "https://app.pulse.example.test", "https://hooks.pulse.example.test/api/webhooks/mollie"},
		// * The fallback is NOT normalised: a PULSE_APP_URL ending in a slash keeps the doubled slash it
		// * always produced, because trimming it would change a URL Mollie already holds.
		{"unset does not trim PULSE_APP_URL", "", "https://app.pulse.example.test/", "https://app.pulse.example.test//api/webhooks/mollie"},
		{"set needs no PULSE_APP_URL", "https://hooks.pulse.example.test", "", "https://hooks.pulse.example.test/api/webhooks/mollie"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &Config{MollieWebhookBaseURL: tc.base, PulseAppURL: tc.app}
			if got := cfg.MollieWebhookURL(); got != tc.want {
				t.Errorf("MollieWebhookURL() = %q, want %q", got, tc.want)
			}
		})
	}
}

// * Analytics import is always on (its kill switch is an Unleash flag), and it seals every connected
// * source's credential under ENCRYPTION_KEY. Production and staging therefore do not boot without a
// * 32-byte key: every import would fail reconnect_required the moment it ran. Elsewhere (development,
// * and tools such as the migrate init container, which runs with ENV unset) Load succeeds and the
// * server leaves the feature unavailable with a warning (ImportKeyUsable). The retired
// * DATA_IMPORT_ENABLED is read by nothing, so it is no way round the rule.
func TestLoad_ImportEncryptionKey(t *testing.T) {
	const good = "0123456789abcdef0123456789abcdef"
	setBoot := func(t *testing.T, env string) {
		t.Setenv("ENV", env)
		t.Setenv("JWT_SECRET", "a-secure-production-secret")
		t.Setenv("IRIS_URL", "http://iris-api.internal.invalid")
		t.Setenv("IRIS_INTERNAL_SECRET", "an-iris-secret")
		t.Setenv("UNLEASH_URL", "http://unleash.internal.invalid:4242/api")
		t.Setenv("UNLEASH_API_TOKEN", "default:production.test-token")
		t.Setenv("HMAC_KEY", "test-hmac-key")
		t.Setenv("MCP_PUBLIC_BASE_URL", "https://pulse-api.ciphera.net")
	}
	for _, tc := range []struct {
		env, key string
		ok       bool
		usable   bool
	}{
		{"production", good, true, true},
		{"production", "", false, false},
		{"production", "too-short", false, false},
		{"production", good + "x", false, false},
		{"staging", good, true, true},
		{"staging", "", false, false},
		{"staging", "too-short", false, false},
		{"development", good, true, true},
		{"development", "", true, false},
		{"development", "too-short", true, false},
		// * ENV unset is development: the migrate init container runs that way, with no key.
		{"", "", true, false},
		{"", good, true, true},
	} {
		t.Run(tc.env+"/"+tc.key, func(t *testing.T) {
			setBoot(t, tc.env)
			t.Setenv("ENCRYPTION_KEY", tc.key)
			cfg, err := Load()
			if tc.ok != (err == nil) {
				t.Fatalf("ok=%v, err=%v", tc.ok, err)
			}
			if tc.ok && cfg.ImportKeyUsable() != tc.usable {
				t.Errorf("ImportKeyUsable() = %v, want %v", cfg.ImportKeyUsable(), tc.usable)
			}
		})
	}

	// * The retired switch is no way round the rule, whichever way it is set.
	for _, v := range []string{"false", "0", "true"} {
		setBoot(t, "production")
		t.Setenv("ENCRYPTION_KEY", "")
		t.Setenv("DATA_IMPORT_ENABLED", v)
		if _, err := Load(); err == nil {
			t.Fatalf("production booted without ENCRYPTION_KEY with DATA_IMPORT_ENABLED=%s", v)
		}
	}
}

// TestLoad_RollupWriterEnabled pins ROLLUP_WRITER_ENABLED's STRICT parse
// (PULSE-182 integration) — unlike every loose *_ENABLED flag elsewhere in
// this file (the retired GA4_IMPORT_ENABLED accepted "1" for ENABLED too),
// this one accepts ONLY the literal strings "true"/"false", defaults to
// false when unset, and fails Load() outright on anything else — see
// RollupWriterEnabled's own doc comment on the Config struct for why.
func TestLoad_RollupWriterEnabled(t *testing.T) {
	t.Setenv("ENV", "development")
	for _, tc := range []struct {
		flag string
		ok   bool
		on   bool
	}{
		{"", true, false},      // unset -> default false, not a startup failure
		{"false", true, false}, // explicit off
		{"true", true, true},   // explicit on
		{"1", false, false},    // NOT accepted here, unlike every loose flag
		{"TRUE", false, false}, // case matters — no normalisation
		{"yes", false, false},
		{"0", false, false},
	} {
		t.Run("flag="+tc.flag, func(t *testing.T) {
			t.Setenv("ROLLUP_WRITER_ENABLED", tc.flag)
			cfg, err := Load()
			if tc.ok != (err == nil) {
				t.Fatalf("ok=%v, err=%v", tc.ok, err)
			}
			if tc.ok && cfg.RollupWriterEnabled != tc.on {
				t.Errorf("RollupWriterEnabled = %v, want %v", cfg.RollupWriterEnabled, tc.on)
			}
		})
	}
}

// TestLoad_TodaySinglePassTimeout pins the PULSE-224 review's second major: the default must sit
// strictly under Postgres' max_standby_streaming_delay (30s), and Load() must FATAL on anything
// at or past that boundary, or at or below zero — never silently accept a value that defeats the
// whole point of the setting (spec §1.3; TodaySinglePassTimeout's own struct doc comment).
func TestLoad_TodaySinglePassTimeout(t *testing.T) {
	t.Setenv("ENV", "development")
	for _, tc := range []struct {
		name string
		flag string
		ok   bool
		want time.Duration
	}{
		{"unset defaults to 25s, not the old 15s", "", true, 25 * time.Second},
		{"29s accepted", "29s", true, 29 * time.Second},
		{"1ns accepted (the floor is exclusive)", "1ns", true, 1},
		{"exactly 30s rejected", "30s", false, 0},
		{"over 30s rejected", "45s", false, 0},
		{"zero rejected", "0s", false, 0},
		{"negative rejected", "-5s", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TODAY_SINGLE_PASS_TIMEOUT", tc.flag)
			cfg, err := Load()
			if tc.ok != (err == nil) {
				t.Fatalf("ok=%v, err=%v", tc.ok, err)
			}
			if tc.ok && cfg.TodaySinglePassTimeout != tc.want {
				t.Errorf("TodaySinglePassTimeout = %v, want %v", cfg.TodaySinglePassTimeout, tc.want)
			}
		})
	}
}

// TestResolveDashboardCHMaxRows pins the three raw-value cases DashboardCHMaxRows' own doc
// comment documents, directly against the pure function — a positive value passes through
// unchanged, a negative value disables the guard unchanged, and zero (unset or literal "0")
// derives from the memory cap at chdashBytesPerRowEstimate bytes/row, including the edge case
// where there is no memory cap to derive from. 🔴 The second case's 536,870 is pinned as a
// LITERAL, not as the formula `(1 << 30) / chdashBytesPerRowEstimate` — this is the row cap
// every deployed environment actually boots with today (ClickHouseMaxQueryMemoryBytes's own
// default IS 1<<30, never the profile's 1.5e9-byte ceiling the first case uses), so a change to
// chdashBytesPerRowEstimate that silently moves this number must fail this test, not just
// relabel itself through the same formula.
func TestResolveDashboardCHMaxRows(t *testing.T) {
	for _, tc := range []struct {
		name                string
		raw, maxQueryMemory int
		want                int
	}{
		{"zero derives from an explicitly-maxed-out memory cap at 2000 bytes/row", 0, 1_500_000_000, 750_000},
		{"zero with the REAL default memory cap (1<<30) derives to the production default", 0, 1 << 30, 536_870},
		{"zero with no memory cap configured derives to zero — nothing to size against", 0, 0, 0},
		{"positive value is used as-is, memory cap ignored entirely", 12345, 1_500_000_000, 12345},
		{"negative value disables the guard, memory cap ignored entirely", -1, 1_500_000_000, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveDashboardCHMaxRows(tc.raw, tc.maxQueryMemory); got != tc.want {
				t.Errorf("resolveDashboardCHMaxRows(%d, %d) = %d, want %d", tc.raw, tc.maxQueryMemory, got, tc.want)
			}
		})
	}
}

// TestLoad_DashboardCHMaxRows is the same cases wired all the way through Load() —
// DASHBOARD_CH_MAX_ROWS end to end, including that an unset value derives from whatever
// CLICKHOUSE_MAX_QUERY_MEMORY_BYTES is actually configured to in THIS Load() call, not a
// hardcoded default. 🔴 "both unset" is its own case, pinned to the literal 536,870 — every
// prior case here left CLICKHOUSE_MAX_QUERY_MEMORY_BYTES explicitly set to 1500000000 even
// while varying DASHBOARD_CH_MAX_ROWS, so none of them ever exercised what Load() actually
// produces when an operator (or, today, every real deployment — neither var appears in
// Infra/Kubernetes/workloads/pulse-backend/ nor any .woodpecker/*.yml) leaves both at their own
// defaults. That combination is "750,000" by the stale doc comment this test used to agree
// with and 536,870 in reality; this case is what would have caught the drift.
func TestLoad_DashboardCHMaxRows(t *testing.T) {
	t.Setenv("ENV", "development")
	for _, tc := range []struct {
		name              string
		maxRowsRaw        string
		maxMemoryBytesRaw string
		want              int
	}{
		{"both unset: the REAL shipped default, not the explicitly-maxed-out figure below", "", "", 536_870},
		{"unset DASHBOARD_CH_MAX_ROWS derives from an explicitly-maxed-out memory cap", "", "1500000000", 750_000},
		{"literal zero also derives", "0", "1500000000", 750_000},
		{"positive value used as-is", "12345", "1500000000", 12345},
		{"negative value disables the guard", "-1", "1500000000", -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DASHBOARD_CH_MAX_ROWS", tc.maxRowsRaw)
			t.Setenv("CLICKHOUSE_MAX_QUERY_MEMORY_BYTES", tc.maxMemoryBytesRaw)
			cfg, err := Load()
			if err != nil {
				t.Fatalf("Load(): %v", err)
			}
			if cfg.DashboardCHMaxRows != tc.want {
				t.Errorf("DashboardCHMaxRows = %d, want %d", cfg.DashboardCHMaxRows, tc.want)
			}
		})
	}
}

// TestLoad_DashboardCHSharedBuildEnabled is the PULSE-282 F4 review blocker's own config pin:
// DASHBOARD_CH_SHARED_BUILD_ENABLED must default FALSE (the rollout ruling's "every new flag OFF
// first"), parse "true"/"false" strictly, and FATAL — never silently
// default either way — on anything else. Before this field existed, cmd/server/main.go built and
// wired a chdash.SharedBuildStore UNCONDITIONALLY; this test, plus cmd/server's own wiring test,
// is what would have caught that if config.Load() itself had been the seam checked.
func TestLoad_DashboardCHSharedBuildEnabled(t *testing.T) {
	t.Setenv("ENV", "development")
	for _, tc := range []struct {
		name string
		raw  string
		ok   bool
		want bool
	}{
		{"unset defaults OFF", "", true, false},
		{"explicit false", "false", true, false},
		{"explicit true", "true", true, true},
		{"invalid value FATALs, never silently false", "on", false, false},
		{"invalid value FATALs, never silently true", "1", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DASHBOARD_CH_SHARED_BUILD_ENABLED", tc.raw)
			cfg, err := Load()
			if tc.ok != (err == nil) {
				t.Fatalf("ok=%v, err=%v", tc.ok, err)
			}
			if !tc.ok {
				return
			}
			if cfg.DashboardCHSharedBuildEnabled != tc.want {
				t.Errorf("DashboardCHSharedBuildEnabled = %v, want %v", cfg.DashboardCHSharedBuildEnabled, tc.want)
			}
		})
	}
}

// * GA4's own Google client (PULSE-140; ruling 29-09-2026, reversing D7): GA4_GOOGLE_CLIENT_ID and
// * GA4_GOOGLE_CLIENT_SECRET, required in production and staging, optional elsewhere (GA4 is then not
// * offered). Who may use GA4 is the ga4-import beta in Unleash, so there is no GA4_IMPORT_ENABLED any more,
// * and setting it changes nothing. 🔴 Search Console's GOOGLE_CLIENT_ID/SECRET are NEVER a fallback: a GA4
// * grant revoked through Search Console's client would revoke that account's Search Console connection.
func TestLoad_GA4Client(t *testing.T) {
	setBoot := func(t *testing.T, env string) {
		t.Setenv("ENV", env)
		t.Setenv("JWT_SECRET", "a-secure-production-secret")
		t.Setenv("IRIS_URL", "http://iris-api.internal.invalid")
		t.Setenv("IRIS_INTERNAL_SECRET", "an-iris-secret")
		t.Setenv("UNLEASH_URL", "http://unleash.internal.invalid:4242/api")
		t.Setenv("UNLEASH_API_TOKEN", "default:production.test-token")
		t.Setenv("HMAC_KEY", "test-hmac-key")
		t.Setenv("MCP_PUBLIC_BASE_URL", "https://pulse-api.ciphera.net")
	}
	for _, tc := range []struct {
		name, env        string
		id, secret       string
		gscID, gscSecret string
		ok, configured   bool
	}{
		{"production, both", "production", "ga4-cid", "ga4-secret", "gsc-cid", "gsc-secret", true, true},
		{"production, none", "production", "", "", "", "", false, false},
		{"production, no secret", "production", "ga4-cid", "", "", "", false, false},
		{"production, only Search Console's client", "production", "", "", "gsc-cid", "gsc-secret", false, false},
		{"staging, both", "staging", "ga4-cid", "ga4-secret", "", "", true, true},
		{"staging, none", "staging", "", "", "", "", false, false},
		{"development, both", "development", "ga4-cid", "ga4-secret", "", "", true, true},
		{"development, none", "development", "", "", "", "", true, false},
		{"development, no id", "development", "", "ga4-secret", "", "", true, false},
		{"development, only Search Console's client", "development", "", "", "gsc-cid", "gsc-secret", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setBoot(t, tc.env)
			t.Setenv("GA4_GOOGLE_CLIENT_ID", tc.id)
			t.Setenv("GA4_GOOGLE_CLIENT_SECRET", tc.secret)
			t.Setenv("GOOGLE_CLIENT_ID", tc.gscID)
			t.Setenv("GOOGLE_CLIENT_SECRET", tc.gscSecret)
			cfg, err := Load()
			if tc.ok != (err == nil) {
				t.Fatalf("ok=%v, err=%v", tc.ok, err)
			}
			if !tc.ok {
				return
			}
			if cfg.GA4ClientConfigured() != tc.configured || cfg.GA4GoogleClientID != tc.id || cfg.GA4GoogleClientSecret != tc.secret {
				t.Errorf("configured=%v id=%q secret set=%v", cfg.GA4ClientConfigured(), cfg.GA4GoogleClientID, cfg.GA4GoogleClientSecret != "")
			}
			// * Search Console's client is untouched by GA4's.
			if cfg.GoogleClientID != tc.gscID || cfg.GoogleClientSecret != tc.gscSecret {
				t.Errorf("Search Console's client changed: %q", cfg.GoogleClientID)
			}
		})
	}

	// * The retired switch is no way round the rule, whichever way it is set.
	for _, v := range []string{"false", "0", "true"} {
		setBoot(t, "production")
		t.Setenv("GA4_GOOGLE_CLIENT_ID", "")
		t.Setenv("GA4_GOOGLE_CLIENT_SECRET", "")
		t.Setenv("GA4_IMPORT_ENABLED", v)
		if _, err := Load(); err == nil {
			t.Fatalf("production booted without GA4's client with GA4_IMPORT_ENABLED=%s", v)
		}
	}
}

// * MCP_EXCLUDED_IMPORT_SOURCES (design §2.3a, M4-h) is empty unless set, keeps only known source
// * ids, and refuses to boot on an unknown one: a typo must not leave served the very source the
// * setting was written to withhold.
func TestLoad_MCPExcludedImportSources(t *testing.T) {
	t.Setenv("ENV", "development")
	for _, tc := range []struct {
		raw  string
		ok   bool
		want []string
	}{
		{"", true, nil},
		{"ga4", true, []string{"ga4"}},
		{" ga4 , matomo,,ga4 ", true, []string{"ga4", "matomo"}},
		{"plausible,umami,fathom,simple_analytics", true, []string{"plausible", "umami", "fathom", "simple_analytics"}},
		{"ga4,google", false, nil},
		{"GA4", false, nil},
	} {
		t.Run(tc.raw, func(t *testing.T) {
			t.Setenv("MCP_EXCLUDED_IMPORT_SOURCES", tc.raw)
			cfg, err := Load()
			if tc.ok != (err == nil) {
				t.Fatalf("ok=%v, err=%v", tc.ok, err)
			}
			if !tc.ok {
				if !strings.Contains(err.Error(), "MCP_EXCLUDED_IMPORT_SOURCES") {
					t.Errorf("the error must name the setting, got %v", err)
				}
				return
			}
			if strings.Join(cfg.MCPExcludedImportSources, ",") != strings.Join(tc.want, ",") {
				t.Errorf("MCPExcludedImportSources = %q, want %q", cfg.MCPExcludedImportSources, tc.want)
			}
		})
	}
}

// * validKey32 returns a base64-encoded, 32-byte key distinct from every
// * other one used in these tests (so a "wrong key used" bug would show up
// * as a decode of the WRONG key, not a coincidentally-matching one).
func validKey32(fill byte) string {
	b := make([]byte, 32)
	for i := range b {
		b[i] = fill
	}
	return base64.StdEncoding.EncodeToString(b)
}

// * INVITE_LINK_HMAC_KEY / INVITE_LINK_ENCRYPTION_KEY (PULSE-92 §5, made
// * unconditional by PULSE-94 Phase 7): base64, 32 raw bytes once decoded,
// * and REQUIRED — boot must fail, not silently run with an empty key. Pulse
// * has been the sole writer of team membership since Phase 5, so every
// * invite-link write route is live from boot; there is no longer a mode
// * where an unset or malformed key is inert.
func TestLoad_InviteLinkKeys(t *testing.T) {
	t.Setenv("ENV", "development")
	goodHMAC := validKey32(0x11)
	goodEnc := validKey32(0x22)

	for _, tc := range []struct {
		name    string
		hmacKey string
		encKey  string
		ok      bool
	}{
		{"both keys set", goodHMAC, goodEnc, true},
		{"missing hmac key", "", goodEnc, false},
		{"missing encryption key", goodHMAC, "", false},
		{"missing both keys", "", "", false},
		{"hmac key not base64", "not-base64!!", goodEnc, false},
		{"hmac key wrong length", base64.StdEncoding.EncodeToString([]byte("too-short")), goodEnc, false},
		{"encryption key wrong length", goodHMAC, base64.StdEncoding.EncodeToString([]byte("short")), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("INVITE_LINK_HMAC_KEY", tc.hmacKey)
			t.Setenv("INVITE_LINK_ENCRYPTION_KEY", tc.encKey)
			cfg, err := Load()
			if tc.ok != (err == nil) {
				t.Fatalf("ok=%v, err=%v", tc.ok, err)
			}
			if !tc.ok {
				if !strings.Contains(err.Error(), "INVITE_LINK_") {
					t.Errorf("the error must name the setting, got %v", err)
				}
				return
			}
			if len(cfg.InviteLinkHMACKey) != 32 {
				t.Errorf("InviteLinkHMACKey length = %d, want 32", len(cfg.InviteLinkHMACKey))
			}
			if len(cfg.InviteLinkEncryptionKey) != 32 {
				t.Errorf("InviteLinkEncryptionKey length = %d, want 32", len(cfg.InviteLinkEncryptionKey))
			}
		})
	}
}

// * PULSE-137: the cmd/ tools' loader must boot on a database credential alone —
// * the pulse-daily-stats-drift CronJob mounts nothing else — while Load() keeps
// * refusing the same environment, because the server does need the invite-link keys.
func TestLoadDatabase_BootsOnADatabaseCredentialAlone(t *testing.T) {
	t.Setenv("ENV", "production")
	t.Setenv("DATABASE_URL", "postgres://tool@db/pulse")
	t.Setenv("INVITE_LINK_HMAC_KEY", "")
	t.Setenv("INVITE_LINK_ENCRYPTION_KEY", "")
	t.Setenv("JWT_SECRET", "")
	t.Setenv("HMAC_KEY", "")

	cfg, err := LoadDatabase()
	if err != nil {
		t.Fatalf("LoadDatabase with only DATABASE_URL: %v", err)
	}
	if cfg.DatabaseURL != "postgres://tool@db/pulse" || cfg.MigrateDatabaseURL != cfg.DatabaseURL {
		t.Errorf("DatabaseURL=%q MigrateDatabaseURL=%q", cfg.DatabaseURL, cfg.MigrateDatabaseURL)
	}
	if _, err := Load(); err == nil {
		t.Fatal("Load() must still refuse this environment — the server's boot rules are unchanged")
	}
}

func TestLoadDatabase_RequiresDatabaseURL(t *testing.T) {
	t.Setenv("DATABASE_URL", "")
	if _, err := LoadDatabase(); err == nil || !strings.Contains(err.Error(), "DATABASE_URL") {
		t.Fatalf("want an error naming DATABASE_URL, got %v", err)
	}
}

// * Both loaders go through applyDatabaseFields; this pins that they agree on every
// * field database.NewClient reads, so a tool never sees a different pool or list.
func TestLoadDatabase_AgreesWithLoadOnDatabaseFields(t *testing.T) {
	t.Setenv("ENV", "development")
	t.Setenv("DATABASE_URL", "postgres://a@db/pulse")
	t.Setenv("MIGRATE_DATABASE_URL", "postgres://m@db/pulse")
	t.Setenv("DB_MAX_OPEN_CONNS", "7")
	t.Setenv("DB_MAX_IDLE_CONNS", "3")
	t.Setenv("MCP_EXCLUDED_IMPORT_SOURCES", "")

	full, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	db, err := LoadDatabase()
	if err != nil {
		t.Fatal(err)
	}
	if full.DatabaseURL != db.DatabaseURL || full.MigrateDatabaseURL != db.MigrateDatabaseURL ||
		full.DBMaxOpenConns != db.DBMaxOpenConns || full.DBMaxIdleConns != db.DBMaxIdleConns ||
		len(full.MCPExcludedImportSources) != len(db.MCPExcludedImportSources) {
		t.Errorf("loaders disagree: Load=%+v LoadDatabase=%+v",
			[]any{full.DatabaseURL, full.MigrateDatabaseURL, full.DBMaxOpenConns, full.DBMaxIdleConns, full.MCPExcludedImportSources},
			[]any{db.DatabaseURL, db.MigrateDatabaseURL, db.DBMaxOpenConns, db.DBMaxIdleConns, db.MCPExcludedImportSources})
	}
	if db.DBMaxOpenConns != 7 || db.DBMaxIdleConns != 3 {
		t.Errorf("pool = %d/%d, want 7/3", db.DBMaxOpenConns, db.DBMaxIdleConns)
	}
}

// TestLoadDatabase_ReadsRedisURLFromTheEnvironment pins the round-3 pre-deploy review's CRITICAL
// finding (02-10-2026): LoadDatabase used to never read REDIS_URL at all, so
// cmd/recompute-daily-stats's -rollups -apply path always received "" and exited 1 on every
// production run. See cmd/recompute-daily-stats's own wiring test for the handoff this feeds.
//
// MUTATION CHECK: reverting LoadDatabase to `cfg := &Config{Env: getEnv("ENV", "development")}`
// (dropping the RedisURL field) makes this red — cfg.RedisURL reverts to "".
func TestLoadDatabase_ReadsRedisURLFromTheEnvironment(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://tool@db/pulse")
	t.Setenv("REDIS_URL", "rediss://redis.internal.invalid:6380/0")

	cfg, err := LoadDatabase()
	if err != nil {
		t.Fatalf("LoadDatabase: %v", err)
	}
	if cfg.RedisURL != "rediss://redis.internal.invalid:6380/0" {
		t.Errorf("RedisURL = %q, want the REDIS_URL env value", cfg.RedisURL)
	}
}

// TestLoadDatabase_RedisURLHasNoDefault pins the other half of the same finding: unlike Load(),
// which defaults REDIS_URL to "redis://localhost:6379/0" so the server always has somewhere to
// aim, LoadDatabase must leave it empty when unset. holdWriterLock reads that emptiness as "not
// configured" and refuses loudly — a localhost default here would instead have it try (and
// perhaps even wrongly succeed against) a Redis that has nothing to do with the live writer.
func TestLoadDatabase_RedisURLHasNoDefault(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://tool@db/pulse")
	t.Setenv("REDIS_URL", "")

	cfg, err := LoadDatabase()
	if err != nil {
		t.Fatalf("LoadDatabase: %v", err)
	}
	if cfg.RedisURL != "" {
		t.Errorf("RedisURL = %q, want empty — LoadDatabase must not default it the way Load() does", cfg.RedisURL)
	}
}

// OPS-27: the Unleash pair. Half a pair never boots; production and staging need both; a fresh
// development clone boots with neither (every flag off).
func TestLoad_UnleashPair(t *testing.T) {
	for _, tc := range []struct {
		env, url, token string
		ok              bool
	}{
		{"production", "", "", false},
		{"staging", "", "", false},
		{"production", "http://unleash.internal.invalid:4242/api", "", false},
		{"production", "", "default:production.x", false},
		{"development", "http://unleash.internal.invalid:4242/api", "", false},
		{"production", "http://unleash.internal.invalid:4242/api", "default:production.x", true},
		{"staging", "http://unleash.internal.invalid:4242/api", "default:development.x", true},
		{"development", "", "", true},
	} {
		t.Run(fmt.Sprintf("%s/url=%t/token=%t", tc.env, tc.url != "", tc.token != ""), func(t *testing.T) {
			t.Setenv("ENV", tc.env)
			t.Setenv("JWT_SECRET", "a-secure-production-secret")
			t.Setenv("HMAC_KEY", "test-hmac-key")
			t.Setenv("IRIS_URL", "http://iris-api.internal.invalid")
			t.Setenv("IRIS_INTERNAL_SECRET", "an-iris-secret")
			t.Setenv("MCP_PUBLIC_BASE_URL", "https://pulse-api.ciphera.net")
			t.Setenv("UNLEASH_URL", tc.url)
			t.Setenv("UNLEASH_API_TOKEN", tc.token)
			cfg, err := Load()
			if tc.ok != (err == nil) {
				t.Fatalf("Load() error = %v, want ok=%t", err, tc.ok)
			}
			if tc.ok && (cfg.UnleashURL != tc.url || cfg.UnleashAPIToken != tc.token) {
				t.Errorf("got url=%q token=%q", cfg.UnleashURL, cfg.UnleashAPIToken)
			}
		})
	}
}

func TestLoad_BarryEvaluationModels(t *testing.T) {
	// * Round 7 (plan §4b): the evaluation models are read as a list.
	t.Setenv("BARRY_EVAL_MODELS", " moonshotai/Kimi-K2.6, Qwen/Qwen3.5-397B-A17B-FP8,,moonshotai/Kimi-K2.6 ")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	if got := strings.Join(cfg.BarryEvalModels, "|"); got != "moonshotai/Kimi-K2.6|Qwen/Qwen3.5-397B-A17B-FP8" {
		t.Errorf("BarryEvalModels = %q", got)
	}
}

func TestLoad_StaanAPIKey(t *testing.T) {
	// * Plan §4c: no key leaves Analyst's web lookup off everywhere; a key is read without the whitespace a pasted
	// * secret can carry.
	t.Setenv("STAAN_API_KEY", "")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	if cfg.StaanAPIKey != "" {
		t.Errorf("StaanAPIKey = %q, want empty", cfg.StaanAPIKey)
	}
	t.Setenv("STAAN_API_KEY", "  sk-test-123\n")
	if cfg, err = Load(); err != nil || cfg.StaanAPIKey != "sk-test-123" {
		t.Errorf("StaanAPIKey = %q (%v)", cfg.StaanAPIKey, err)
	}
}
