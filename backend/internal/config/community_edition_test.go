//go:build community

package config

import (
	"encoding/base64"
	"strings"
	"testing"
	"time"
)

// communityEnv is the smallest production environment a Community Edition install can boot with: the keys its
// setup script generates, the one address, and the three stores (ClickHouse with its three logins: the dashboard's
// reader, the writer and the ingest lanes). Every Cloud service is absent, and so is every switch of Cloud's move
// to ClickHouse.
func communityEnv(t *testing.T) {
	t.Helper()
	for k, v := range map[string]string{
		"PULSE_EDITION":              "community",
		"ENV":                        "production",
		"PUBLIC_URL":                 "https://analytics.example.com/",
		"DATABASE_URL":               "postgres://pulse:pw@postgres:5432/pulse?sslmode=disable",
		"REDIS_URL":                  "redis://redis:6379/0",
		"CLICKHOUSE_ADDR":            "clickhouse:9000",
		"CLICKHOUSE_USERNAME":        "pulse_dashboard",
		"CLICKHOUSE_PASSWORD":        "pw-dashboard",
		"CLICKHOUSE_WRITER_USERNAME": "pulse_backend_writer",
		"CLICKHOUSE_WRITER_PASSWORD": "pw-writer",
		"CLICKHOUSE_INGEST_USERNAME": "pulse_ingest",
		"CLICKHOUSE_INGEST_PASSWORD": "pw-ingest",
		"JWT_SECRET":                 strings.Repeat("j", 48),
		"HMAC_KEY":                   strings.Repeat("h", 48),
		"ENCRYPTION_KEY":             strings.Repeat("e", 32),
		"IDENTITY_HASH_SECRET":       strings.Repeat("i", 48),
		"INVITE_LINK_HMAC_KEY":       "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=",
		"INVITE_LINK_ENCRYPTION_KEY": "ZmVkY2JhOTg3NjU0MzIxMGZlZGNiYTk4NzY1NDMyMTA=",
	} {
		t.Setenv(k, v)
	}
}

func TestCommunityLoadsWithoutCloudServices(t *testing.T) {
	communityEnv(t)
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() = %v; a Community Edition install with no Iris, Unleash, GA4 client or Ciphera ID must boot", err)
	}
	const origin = "https://analytics.example.com"
	for name, got := range map[string]string{
		"PublicURL": cfg.PublicURL, "PulseAppURL": cfg.PulseAppURL, "FrontendURL": cfg.FrontendURL,
		"MCPPublicBaseURL": cfg.MCPPublicBaseURL, "CORSOrigin": cfg.CORSOrigin, "SiteLookupOrigins": cfg.SiteLookupOrigins,
	} {
		if got != origin {
			t.Errorf("%s = %q, want %q (PUBLIC_URL, trailing slash removed)", name, got, origin)
		}
	}
	for name, got := range map[string]string{
		"CipheraIDURL": cfg.CipheraIDURL, "CaptchaServiceURL": cfg.CaptchaServiceURL, "WhatsNewFeedURL": cfg.WhatsNewFeedURL,
	} {
		if got != "" {
			t.Errorf("%s = %q: nothing may point at a Ciphera service in the Community Edition", name, got)
		}
	}
	if len(cfg.TrustedProxies) == 0 {
		t.Error("TrustedProxies is empty: the defaults must apply when TRUSTED_PROXIES is unset")
	}
	// * Production's post-cut analytics, with none of Cloud's switches set.
	if cfg.IngestTarget != IngestTargetClickHouse || cfg.DashboardEngine != "clickhouse" || !cfg.ImportMirror ||
		!cfg.RollupWriterEnabled || !cfg.CHReadsEnabled || cfg.CerberusHoldsVisibilityOff {
		t.Errorf("ingest %q, engine %q, import mirror %v, rollup writer %v, reads %v, holds hidden %v; want "+
			"the ClickHouse path production runs", cfg.IngestTarget, cfg.DashboardEngine, cfg.ImportMirror,
			cfg.RollupWriterEnabled, cfg.CHReadsEnabled, cfg.CerberusHoldsVisibilityOff)
	}
}

func TestCommunityAnExplicitAddressWins(t *testing.T) {
	communityEnv(t)
	t.Setenv("FRONTEND_URL", "https://dash.example.com")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.FrontendURL != "https://dash.example.com" {
		t.Errorf("FrontendURL = %q, want the operator's own value", cfg.FrontendURL)
	}
}

func TestCommunityRefusesWhatItCannotUse(t *testing.T) {
	cases := map[string]struct {
		key, value, wantInErr string
	}{
		"no PUBLIC_URL":        {"PUBLIC_URL", "", "PUBLIC_URL is required"},
		"PUBLIC_URL with path": {"PUBLIC_URL", "https://example.com/pulse", "PUBLIC_URL is unusable"},
		"plain http":           {"PUBLIC_URL", "http://example.com", "PUBLIC_URL is unusable"},
		"an Iris address":      {"IRIS_URL", "http://iris.example", "IRIS_URL"},
		"a Mollie key":         {"MOLLIE_API_KEY", "live_x", "MOLLIE_API_KEY"},
		"Ciphera ID":           {"CIPHERA_ID_URL", "http://id.example", "CIPHERA_ID_URL"},
		"introspection":        {"SESSION_VERIFY", "introspect", "SESSION_VERIFY must be \"local\""},
		"bad proxies":          {"TRUSTED_PROXIES", "nope", "TRUSTED_PROXIES is unusable"},
		"a Cloud edition env":  {"PULSE_EDITION", "cloud", "this binary is the community edition"},
		// * Cloud's switches for its move to ClickHouse, even at the value the Community Edition sets itself.
		"the ingest target":    {"INGEST_TARGET", "postgres", "remove INGEST_TARGET: Cloud's switches"},
		"the same target":      {"INGEST_TARGET", "clickhouse", "remove INGEST_TARGET: Cloud's switches"},
		"a read surface":       {"CH_READ_STATS", "off", "remove CH_READ_STATS: Cloud's switches"},
		"the dashboard engine": {"DASHBOARD_ENGINE", "postgres", "remove DASHBOARD_ENGINE: Cloud's switches"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			communityEnv(t)
			t.Setenv(tc.key, tc.value)
			_, err := Load()
			if err == nil || !strings.Contains(err.Error(), tc.wantInErr) {
				t.Errorf("Load() = %v, want an error containing %q", err, tc.wantInErr)
			}
		})
	}
}

// SETUP_CODE (review F1): unset, the accounts make a code at each start; set, it must be 16 to 128 characters an
// address carries as they are, and a refusal never prints the value.
func TestCommunitySetupCode(t *testing.T) {
	communityEnv(t)
	cfg, err := Load()
	if err != nil || cfg.SetupCode != "" {
		t.Fatalf("unset: SetupCode %q, err %v; want empty (the accounts make one)", cfg.SetupCode, err)
	}
	for _, good := range []string{"0123456789abcdef0123456789abcdef", "Abc-def_0123456789", strings.Repeat("a", 128)} {
		t.Setenv("SETUP_CODE", good)
		cfg, err := Load()
		if err != nil || cfg.SetupCode != good {
			t.Errorf("SETUP_CODE=%q: SetupCode %q, err %v; want it kept", good, cfg.SetupCode, err)
		}
	}
	for _, bad := range []string{"short-code-15ch", strings.Repeat("a", 129), "abcdefghijklmnop/q", "abcdefghijklmnop q",
		"abcdefghijklmnop?q", "abcdefghijklmnöpq"} {
		t.Setenv("SETUP_CODE", bad)
		_, err := Load()
		if err == nil || !strings.Contains(err.Error(), "SETUP_CODE must be 16 to 128 characters") {
			t.Errorf("SETUP_CODE=%q: err %v; want the boot refused", bad, err)
		} else if strings.Contains(err.Error(), bad) {
			t.Errorf("SETUP_CODE=%q: the refusal prints the value: %v", bad, err)
		}
	}
}

// TestCommunityLoadDatabaseRefusesCloudsSwitches: the day-state builder and the operator tools load through
// LoadDatabase, and refuse Cloud's migration switches as the server does.
func TestCommunityLoadDatabaseRefusesCloudsSwitches(t *testing.T) {
	communityEnv(t)
	if _, err := LoadDatabase(); err != nil {
		t.Fatalf("LoadDatabase() = %v", err)
	}
	t.Setenv("CH_READS", "off")
	if _, err := LoadDatabase(); err == nil || !strings.Contains(err.Error(), "remove CH_READS: Cloud's switches") {
		t.Errorf("LoadDatabase() = %v, want the switch refused", err)
	}
}

// The Community Edition's server builds the per-day state itself (cmd/server/community.go startDayState), so its
// dashboard reads production's way by default: up to 745 h raw, longer ranges from the day state, the open day too. An
// operator's own values still win, and the builder's own login comes as a pair.
func TestCommunityDashboardRangesReadTheServersDayState(t *testing.T) {
	communityEnv(t)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DashboardCHMaxRange != 745*time.Hour || cfg.DashboardCHDaystate != "on" || !cfg.DaystateOpenDay {
		t.Fatalf("defaults: max range %s, day state %q, open day %v; want 745h, on, true",
			cfg.DashboardCHMaxRange, cfg.DashboardCHDaystate, cfg.DaystateOpenDay)
	}
	if cfg.ClickHouseDaystateUsername != "" {
		t.Errorf("no day-state login is set, got %q", cfg.ClickHouseDaystateUsername)
	}

	t.Setenv("DASHBOARD_CH_MAX_RANGE", "48h")
	t.Setenv("DASHBOARD_CH_DAYSTATE", "off")
	t.Setenv("DAYSTATE_OPEN_DAY", "off")
	t.Setenv("CLICKHOUSE_DAYSTATE_USERNAME", "pulse_daystate")
	t.Setenv("CLICKHOUSE_DAYSTATE_PASSWORD", "secret")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DashboardCHMaxRange != 48*time.Hour || cfg.DashboardCHDaystate != "off" || cfg.DaystateOpenDay {
		t.Errorf("an operator's values must win: %s, %q, %v", cfg.DashboardCHMaxRange, cfg.DashboardCHDaystate, cfg.DaystateOpenDay)
	}
	if cfg.ClickHouseDaystateUsername != "pulse_daystate" || cfg.ClickHouseDaystatePassword != "secret" {
		t.Errorf("the day-state login was not read: %q", cfg.ClickHouseDaystateUsername)
	}

	t.Setenv("CLICKHOUSE_DAYSTATE_PASSWORD", "")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "must be set together") {
		t.Fatalf("a day-state login without its password: %v", err)
	}
}

// TestCommunityRunsOnOneClickHouseLogin: an install sets ONE ClickHouse login (plan §20, item 3). The writer and the
// ingest lanes then use CLICKHOUSE_USERNAME's login; a pair the operator sets is kept, and half a pair is still the
// typo it is in Cloud. (Cloud's own rule, an unset pair stays unset: TestLoad_ClickHouseWriterIdentity.)
func TestCommunityRunsOnOneClickHouseLogin(t *testing.T) {
	communityEnv(t)
	for _, k := range []string{"CLICKHOUSE_WRITER_USERNAME", "CLICKHOUSE_WRITER_PASSWORD", "CLICKHOUSE_INGEST_USERNAME",
		"CLICKHOUSE_INGEST_PASSWORD"} {
		t.Setenv(k, "")
	}
	t.Setenv("CLICKHOUSE_USERNAME", "pulse")
	t.Setenv("CLICKHOUSE_PASSWORD", "pw-one")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() with one ClickHouse login = %v", err)
	}
	for name, got := range map[string][2]string{
		"writer": {cfg.ClickHouseWriterUsername, cfg.ClickHouseWriterPassword},
		"ingest": {cfg.ClickHouseIngestUsername, cfg.ClickHouseIngestPassword},
	} {
		if got != [2]string{"pulse", "pw-one"} {
			t.Errorf("the %s login is %q, want CLICKHOUSE_USERNAME's (pulse)", name, got[0])
		}
	}

	// * The ClickHouse image's default user, without a password, is one login too.
	t.Setenv("CLICKHOUSE_USERNAME", "")
	t.Setenv("CLICKHOUSE_PASSWORD", "")
	if cfg, err = Load(); err != nil || cfg.ClickHouseWriterUsername != "default" || cfg.ClickHouseIngestUsername != "default" {
		t.Errorf("the default user without a password: %v, writer %q, ingest %q", err, cfg.ClickHouseWriterUsername,
			cfg.ClickHouseIngestUsername)
	}

	t.Setenv("CLICKHOUSE_WRITER_USERNAME", "pulse_backend_writer")
	t.Setenv("CLICKHOUSE_WRITER_PASSWORD", "pw-writer")
	if cfg, err = Load(); err != nil || cfg.ClickHouseWriterUsername != "pulse_backend_writer" || cfg.ClickHouseIngestUsername != "default" {
		t.Errorf("a writer login set on its own must win and the ingest one stay the main login: %v, %q, %q", err,
			cfg.ClickHouseWriterUsername, cfg.ClickHouseIngestUsername)
	}
	t.Setenv("CLICKHOUSE_INGEST_USERNAME", "pulse_ingest")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "must be set together") {
		t.Errorf("an ingest login without its password: %v", err)
	}
}

// secretKeyEnv is communityEnv with SECRET_KEY in place of the six keys it stands for.
func secretKeyEnv(t *testing.T, secret string) {
	t.Helper()
	communityEnv(t)
	for _, k := range communityKeys {
		t.Setenv(k.name, "")
	}
	t.Setenv("SECRET_KEY", secret)
}

// TestCommunitySecretKeyKnownAnswer pins the derivation (HKDF-SHA256, salt "pulse-ce/SECRET_KEY/v1", each key's
// setting name as the label): a change to any of it changes every install's keys. The expected values were computed
// with an HKDF written from RFC 5869 in Python (hmac and hashlib), checked first against the RFC's test case 1.
func TestCommunitySecretKeyKnownAnswer(t *testing.T) {
	secretKeyEnv(t, "ce-known-answer-secret-key-0123456789abcdef")
	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() with SECRET_KEY alone = %v", err)
	}
	b64 := func(b []byte) string { return base64.StdEncoding.EncodeToString(b) }
	for name, got := range map[string][2]string{
		"JWT_SECRET":                 {cfg.JWTSecret, "c4096fa36c8f0a0e02fb38819b9f6792e51b23dfcfe0f1a52bbf3b17a2c52772"},
		"HMAC_KEY":                   {cfg.HMACKey, "04b20a8c775aae0885c447426bb064ca01125d312bf92503e140ae226e2bdd67"},
		"ENCRYPTION_KEY":             {cfg.EncryptionKey, "CpW43Tlk17dtApXSC0L916xT66bcF1ex"},
		"IDENTITY_HASH_SECRET":       {cfg.IdentityHashSecret, "1a8ba199d9967ad744871739243da586623e5fcc306c3fc9abe5bcbc27321482"},
		"INVITE_LINK_HMAC_KEY":       {b64(cfg.InviteLinkHMACKey), "dAsCBDGLsH0A1udAfTuiFvB1AWVG622HuJR96hag+40="},
		"INVITE_LINK_ENCRYPTION_KEY": {b64(cfg.InviteLinkEncryptionKey), "DkgrUoufLGwoQRv4zYKU7w1Ne7o5r3WnblODErIdpto="},
	} {
		if got[0] != got[1] {
			t.Errorf("%s derived as %q, want %q", name, got[0], got[1])
		}
	}
	if len(cfg.EncryptionKey) != 32 || !cfg.ImportKeyUsable() {
		t.Errorf("the derived ENCRYPTION_KEY is %d bytes; AES-256 needs 32", len(cfg.EncryptionKey))
	}
	if strings.Join(cfg.DerivedKeys, ",") != "JWT_SECRET,HMAC_KEY,ENCRYPTION_KEY,IDENTITY_HASH_SECRET,"+
		"INVITE_LINK_HMAC_KEY,INVITE_LINK_ENCRYPTION_KEY" {
		t.Errorf("DerivedKeys = %v", cfg.DerivedKeys)
	}
}

// TestCommunitySecretKeyExplicitKeysWin: a key the operator sets is used as set, and only the others are derived.
func TestCommunitySecretKeyExplicitKeysWin(t *testing.T) {
	secretKeyEnv(t, strings.Repeat("s", 64))
	t.Setenv("JWT_SECRET", strings.Repeat("j", 48))
	t.Setenv("INVITE_LINK_HMAC_KEY", "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY=")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.JWTSecret != strings.Repeat("j", 48) || string(cfg.InviteLinkHMACKey) != "0123456789abcdef0123456789abcdef" {
		t.Errorf("an explicit key was overwritten: JWT %q, invite HMAC %q", cfg.JWTSecret, cfg.InviteLinkHMACKey)
	}
	if strings.Join(cfg.DerivedKeys, ",") != "HMAC_KEY,ENCRYPTION_KEY,IDENTITY_HASH_SECRET,INVITE_LINK_ENCRYPTION_KEY" {
		t.Errorf("DerivedKeys = %v, want the four keys not set", cfg.DerivedKeys)
	}
	other := *cfg
	secretKeyEnv(t, strings.Repeat("t", 64))
	if cfg, err = Load(); err != nil || cfg.HMACKey == other.HMACKey || cfg.JWTSecret == other.JWTSecret {
		t.Errorf("another SECRET_KEY must give other keys: %v", err)
	}
}

// TestCommunitySecretKeyRefusals: a short SECRET_KEY, and an install with neither SECRET_KEY nor its six keys, do
// not start, and the refusal names SECRET_KEY.
func TestCommunitySecretKeyRefusals(t *testing.T) {
	secretKeyEnv(t, "too-short")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "SECRET_KEY must be at least 32 characters") {
		t.Errorf("a short SECRET_KEY: %v", err)
	}
	secretKeyEnv(t, "")
	_, err := Load()
	if err == nil || !strings.Contains(err.Error(), "SECRET_KEY is required") || !strings.Contains(err.Error(), "JWT_SECRET") {
		t.Errorf("no SECRET_KEY and no keys: %v; want a refusal naming SECRET_KEY and the missing keys", err)
	}
}
