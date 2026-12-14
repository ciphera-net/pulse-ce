//go:build community

package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/alicebob/miniredis/v2"
	"github.com/ciphera/pulse-backend/internal/ceauth"
	"github.com/ciphera/pulse-backend/internal/ceauth/passkeytest"
	"github.com/google/uuid"
	_ "github.com/lib/pq"
)

// ceBootSecretKey is the install's one generated secret, from which the server derives every key it needs.
const ceBootSecretKey = "ce-boot-secret-key-0123456789abcdef0123456789abcdef0123456789"

// communityBootEnv is everything the Community Edition documents for a server, and nothing else: the edition, the
// three stores (ClickHouse with ONE login, the admin the ClickHouse image creates, as an install runs it), the one
// address, SECRET_KEY and SETUP_CODE (as setup.sh writes them). None of Cloud's switches for its move to ClickHouse and no trace collector:
// TestCommunityBoot fails if one is added here.
func communityBootEnv(pgURL, chAddr, chUser, chPassword, redisAddr string, port int) []string {
	return []string{
		"PULSE_EDITION=community", "ENV=production", fmt.Sprintf("PORT=%d", port),
		"PUBLIC_URL=https://analytics.ce-boot.example",
		"DATABASE_URL=" + pgURL, "REDIS_URL=redis://" + redisAddr + "/0",
		"CLICKHOUSE_ADDR=" + chAddr, "CLICKHOUSE_USERNAME=" + chUser, "CLICKHOUSE_PASSWORD=" + chPassword,
		"SECRET_KEY=" + ceBootSecretKey,
		// * SETUP_CODE as setup.sh writes it: the first account then takes the code (review F1), the path this test
		// * walks end to end. A server without it takes no code (the one-click templates since 14-12-2026), which
		// * internal/ceauth's TestCommunitySetupCodeMatches and TestCommunitySetupWithoutACodeTakesNone cover.
		"SETUP_CODE=" + ceBootSetupCodeSet,
	}
}

// ceBootSetupCodeSet is the SETUP_CODE communityBootEnv sets, in setup.sh's form (32 hex characters).
const ceBootSetupCodeSet = "c0ffee00c0ffee00c0ffee00c0ffee00"

// ceBootCloudSwitches are what communityBootEnv must never carry: Cloud's switches for its move to ClickHouse
// (internal/config/community.go, communityFixedSettings) and a trace collector.
var ceBootCloudSwitches = []string{"INGEST_", "CH_READ", "CH_ENGAGEMENT_READ=", "CH_IMPORT_MIRROR=", "DASHBOARD_ENGINE",
	"TODAY_SINGLE_PASS=", "ROLLUP_WRITER_ENABLED=", "CERBERUS_HOLDS_VISIBILITY=", "OTEL_"}

// TestCommunityBoot proves the Community Edition's boot contract end to end (an internal note
// 06-12-2026-pulse-community-edition-plan.md, Phase 1, "Done when"). Against an EMPTY Postgres database, an EMPTY
// ClickHouse and an empty Redis, it builds the three binaries an install runs with the edition's tags (ceBootTags:
// -tags community for the free edition, which CI runs, or -tags 'community paid') and runs them in the install's
// order: migrate (Postgres), clickhouse-schema (as the one ClickHouse login), then the server with communityBootEnv
// alone. Then one tracker pageview, sent as a browser sends it, is accepted and stored in ClickHouse, and the dashboard
// API, called with the session of the install's first account, counts it. Last, the edition's email
// (ceBootMailStart): the paid edition's messages, caught in this process (community_mail_test.go), or the free
// edition's proof that it has none (community_nomail_test.go).
//
// Env (.woodpecker/ce-boot.yml, whose services are its own and start empty): CE_BOOT_DATABASE_URL,
// CE_BOOT_CLICKHOUSE_ADDR (native protocol) and the ClickHouse login the image creates, CE_BOOT_CLICKHOUSE_ADMIN_USER
// and _PASSWORD. Redis is an in-process miniredis.
func TestCommunityBoot(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and boots the real binaries; not in -short")
	}
	need := func(k string) string {
		v := os.Getenv(k)
		if v == "" {
			t.Skipf("%s not set; the Community Edition boot test runs in .woodpecker/ce-boot.yml", k)
		}
		return v
	}
	pgURL, chAddr := need("CE_BOOT_DATABASE_URL"), need("CE_BOOT_CLICKHOUSE_ADDR")
	adminUser, adminPassword := need("CE_BOOT_CLICKHOUSE_ADMIN_USER"), need("CE_BOOT_CLICKHOUSE_ADMIN_PASSWORD")
	ctx := context.Background()

	// * The stores start empty, as on an install's first boot. A service can accept connections before it is ready
	// * (Postgres restarts once after its first initialisation), so each is pinged until it answers.
	pg, err := sql.Open("postgres", pgURL)
	if err != nil {
		t.Fatal(err)
	}
	defer pg.Close()
	ch := chdriver.OpenDB(&chdriver.Options{Addr: []string{chAddr},
		Auth: chdriver.Auth{Database: "default", Username: adminUser, Password: adminPassword}})
	defer ch.Close()
	ceBootWait(t, 90*time.Second, "Postgres and ClickHouse to answer", func() error {
		if err := pg.PingContext(ctx); err != nil {
			return err
		}
		return ch.PingContext(ctx)
	})
	var pgTables, chTables int
	if err := pg.QueryRow(`SELECT count(*) FROM pg_tables WHERE schemaname NOT IN ('pg_catalog', 'information_schema')`).Scan(&pgTables); err != nil {
		t.Fatalf("read the Postgres catalogue: %v", err)
	}
	if err := ch.QueryRowContext(ctx, `SELECT count() FROM system.tables WHERE database IN ('pulse', 'pulse_imported')`).Scan(&chTables); err != nil {
		t.Fatalf("read the ClickHouse catalogue: %v", err)
	}
	if pgTables != 0 || chTables != 0 {
		t.Fatalf("the stores are not empty (Postgres: %d tables; ClickHouse pulse and pulse_imported: %d): this test "+
			"proves a first boot", pgTables, chTables)
	}

	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	for _, tool := range []string{"migrate", "clickhouse-schema", "server", "pulse-admin"} {
		build := exec.Command("go", "build", "-mod=vendor", "-tags", ceBootTags, "-o", filepath.Join(bin, tool), "./cmd/"+tool)
		build.Dir, build.Env = root, append(os.Environ(), "CGO_ENABLED=0")
		if out, err := build.CombinedOutput(); err != nil {
			t.Fatalf("go build -tags %q ./cmd/%s: %v\n%s", ceBootTags, tool, err, out)
		}
	}

	rds := miniredis.RunT(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	env := communityBootEnv(pgURL, chAddr, adminUser, adminPassword, rds.Addr(), port)
	// * The edition's email: in the paid edition, connected as an operator connects it, to a catcher in this process
	// * (community_mail_test.go); the free edition has none (community_nomail_test.go). And the dashboard's address the
	// * setup address and the emails link to.
	mail := ceBootMailStart(t)
	env = append(append(env, mail.env...), "FRONTEND_URL=https://ce-boot-app.example",
		// * The daily check-in goes nowhere from a test (its first post waits 10 minutes anyway).
		"PULSE_PING_URL=http://127.0.0.1:9/api/v1/ce/ping")
	for _, kv := range env {
		for _, cloud := range ceBootCloudSwitches {
			if strings.HasPrefix(kv, cloud) {
				t.Fatalf("communityBootEnv sets %s: the Community Edition must boot without it", kv)
			}
		}
	}

	// * The install's own steps, in its order. migrate reads migrations/ from its working directory.
	ceBootRun(t, root, env, filepath.Join(bin, "migrate"))
	ceBootRun(t, root, []string{"CLICKHOUSE_ADDR=" + chAddr, "CLICKHOUSE_USER=" + adminUser,
		"CLICKHOUSE_PASSWORD=" + adminPassword, "CLICKHOUSE_DATABASE=pulse"}, filepath.Join(bin, "clickhouse-schema"))

	// * A team and its site. Its member is the install's first person, made through the accounts API below.
	org, creator, role, site := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	domain := "ce-boot-" + site[:8] + ".example"
	for _, q := range []struct {
		sql  string
		args []any
	}{
		// * The id twice, as two parameters: one parameter cannot be both the uuid id and the text slug.
		{`INSERT INTO organizations (id, name, slug, created_at, updated_at) VALUES ($1, 'CE boot', $2, NOW(), NOW())`, []any{org, org}},
		{`INSERT INTO organization_roles (id, organization_id, name, slug, is_builtin, permissions) VALUES ($1, $2, 'Owner', 'owner', TRUE, '{}')`, []any{role, org}},
		// * The other two built-in roles every team has (database.seedBuiltinRolesTx): an invite link names one.
		{`INSERT INTO organization_roles (id, organization_id, name, slug, is_builtin, permissions) VALUES ($1, $2, 'Admin', 'admin', TRUE, '{}')`, []any{uuid.NewString(), org}},
		{`INSERT INTO organization_roles (id, organization_id, name, slug, is_builtin, permissions) VALUES ($1, $2, 'Member', 'member', TRUE, '{}')`, []any{uuid.NewString(), org}},
		{`INSERT INTO sites (id, user_id, organization_id, domain, name, slug) VALUES ($1, $2, $3, $4, 'CE boot', $4)`, []any{site, creator, org, domain}},
	} {
		if _, err := pg.Exec(q.sql, q.args...); err != nil {
			t.Fatalf("seed: %v\n%s", err, q.sql)
		}
	}

	// * The image's dashboard, which the server's front door passes every path outside its own to
	// * (community_frontdoor.go): a stub that names itself.
	dashboard := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-CE-Boot-Dashboard", "yes")
		_, _ = io.WriteString(w, "dashboard "+r.URL.Path)
	}))
	t.Cleanup(dashboard.Close)

	cmd := exec.Command(filepath.Join(bin, "server"))
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"),
		"DASHBOARD_INTERNAL_URL=" + dashboard.URL}, env...)
	// * The server runs as the image runs it, beside a VERSION file (the update notice compares with it).
	cmd.Dir = t.TempDir()
	if err := os.WriteFile(filepath.Join(cmd.Dir, "VERSION"), []byte("1.2.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := &syncBuffer{}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	t.Cleanup(func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-exited:
		case <-time.After(15 * time.Second):
			_ = cmd.Process.Kill()
		}
	})
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	started := time.Now()
	for healthy := false; !healthy; {
		if time.Since(started) > 60*time.Second {
			t.Fatalf("/health did not answer 200 within 60 s of start:\n%s", out.String())
		}
		select {
		case err := <-exited:
			t.Fatalf("the server exited during boot (%v):\n%s", err, out.String())
		case <-time.After(250 * time.Millisecond):
		}
		if resp, err := http.Get(base + "/health"); err == nil {
			healthy = resp.StatusCode == http.StatusOK
			_ = resp.Body.Close()
		}
	}
	t.Logf("/health 200 after %s", time.Since(started).Round(10*time.Millisecond))
	for _, want := range []*regexp.Regexp{
		regexp.MustCompile(`pulse-backend edition.*\bcommunity\b`),
		regexp.MustCompile(`tracing off: OTEL_EXPORTER_OTLP_ENDPOINT is not set`),
		regexp.MustCompile(`ingest cut ON`),
		regexp.MustCompile(`day-state builder running in the server`),
		regexp.MustCompile(`front door on: the server answers its own paths and passes the rest to the dashboard`),
		// * SECRET_KEY alone stands for all six keys (communityBootEnv sets none of them).
		regexp.MustCompile(`keys derived from SECRET_KEY.*JWT_SECRET,HMAC_KEY,ENCRYPTION_KEY,IDENTITY_HASH_SECRET,INVITE_LINK_HMAC_KEY,INVITE_LINK_ENCRYPTION_KEY`),
	} {
		if !want.MatchString(out.String()) {
			t.Errorf("boot log lacks %s", want)
		}
	}

	// * One port for the whole install: the server's own paths stay the server's, every other path (the dashboard's
	// * pages, its own /api routes, the tracker script) reaches the dashboard, and /metrics is not published.
	for path, wantDashboard := range map[string]bool{
		"/": true, "/login": true, "/script.js": true, "/api/auth/refresh": true, "/metrics": true,
		"/health": false, "/api/v1/auth/setup/status": false, "/.well-known/oauth-authorization-server": false,
	} {
		resp, err := http.Get(base + path)
		if err != nil {
			t.Fatalf("GET %s through the front door: %v", path, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if got := resp.Header.Get("X-CE-Boot-Dashboard") == "yes"; got != wantDashboard {
			t.Errorf("GET %s: reached the dashboard %v, want %v (status %d, %.80q)", path, got, wantDashboard,
				resp.StatusCode, body)
		}
	}

	// * The install's first person, through the edition's own accounts (internal/ceauth): the set-up, which takes the
	// * setup code and works once, a refused password, and a sign-in whose address differs only in case.
	// *
	// * The setup code (review F1): communityBootEnv sets SETUP_CODE, as setup.sh does, so the server logged the address
	// * that carries it, the line the first run sends a person to. Everything below takes the code from that line, which
	// * must carry the code that was set.
	setupCode := ceBootSetupCode(t, out)
	withCode := map[string]string{ceauth.SetupCodeHeader: setupCode}
	wrongCode := map[string]string{ceauth.SetupCodeHeader: strings.Repeat("0", len(setupCode))}
	type setupStatusAnswer struct {
		SetupRequired  bool  `json:"setup_required"`
		SetupCodeValid *bool `json:"setup_code_valid"`
	}
	for _, tc := range []struct {
		name    string
		headers map[string]string
		valid   bool
	}{{"no code", nil, false}, {"a wrong code", wrongCode, false}, {"the logged code", withCode, true}} {
		var got setupStatusAnswer
		ceBootSendHeaders(t, out, http.MethodGet, base+"/api/v1/auth/setup/status", tc.headers, nil, http.StatusOK, &got)
		if !got.SetupRequired || got.SetupCodeValid == nil || *got.SetupCodeValid != tc.valid {
			t.Fatalf("GET /api/v1/auth/setup/status, %s: %+v; want the first account asked for, the code valid %v",
				tc.name, got, tc.valid)
		}
	}
	// * The public site look-up answers during the first run only (review F6), and only with the code (F1): without
	// * it 403, with it the look-up's handler, which refuses an empty body with 400; after the first account the
	// * guard answers 404 before the handler.
	ceBootSendHeaders(t, out, http.MethodPost, base+"/api/tools/site-lookup", nil, map[string]string{}, http.StatusForbidden, nil)
	ceBootSendHeaders(t, out, http.MethodPost, base+"/api/tools/site-lookup", wrongCode, map[string]string{}, http.StatusForbidden, nil)
	ceBootSendHeaders(t, out, http.MethodPost, base+"/api/tools/site-lookup", withCode, map[string]string{}, http.StatusBadRequest, nil)
	password := "a long enough password"
	first := map[string]string{"name": "CE Boot", "email": "admin@ce-boot.example", "password": password}
	ceBootSendHeaders(t, out, http.MethodPost, base+"/api/v1/auth/setup", nil, first, http.StatusForbidden, nil)
	ceBootSendHeaders(t, out, http.MethodPost, base+"/api/v1/auth/setup", wrongCode, first, http.StatusForbidden, nil)
	var setup ceBootTokens
	ceBootSendHeaders(t, out, http.MethodPost, base+"/api/v1/auth/setup", withCode, first, http.StatusCreated, &setup)
	if setup.User.ID == "" || !setup.User.IsInstanceAdmin || setup.AccessToken == "" || setup.RefreshToken == "" {
		t.Fatalf("POST /api/v1/auth/setup: %+v; want the admin and both tokens", setup)
	}
	ceBootSendHeaders(t, out, http.MethodPost, base+"/api/v1/auth/setup", withCode,
		map[string]string{"name": "Second", "email": "second@ce-boot.example", "password": password}, http.StatusConflict, nil)
	ceBootSendHeaders(t, out, http.MethodPost, base+"/api/tools/site-lookup", withCode, map[string]string{}, http.StatusNotFound, nil)
	var closed setupStatusAnswer
	ceBootSendHeaders(t, out, http.MethodGet, base+"/api/v1/auth/setup/status", withCode, nil, http.StatusOK, &closed)
	if closed.SetupRequired || closed.SetupCodeValid != nil {
		t.Fatalf("GET /api/v1/auth/setup/status after the first account: %+v; want no first account asked for, and "+
			"nothing said about the code", closed)
	}
	ceBootCall(t, out, http.MethodPost, base+"/api/v1/auth/login", "",
		map[string]string{"email": "admin@ce-boot.example", "password": "not the password at all"}, http.StatusUnauthorized, nil)
	var login ceBootTokens
	ceBootCall(t, out, http.MethodPost, base+"/api/v1/auth/login", "",
		map[string]string{"email": "Admin@CE-Boot.example", "password": password}, http.StatusOK, &login)
	user := login.User.ID
	if user != setup.User.ID || login.RefreshToken == "" {
		t.Fatalf("POST /api/v1/auth/login: %+v; want the same person as the set-up", login)
	}
	if _, err := pg.Exec(`INSERT INTO organization_members (user_id, organization_id, role_id, joined_at) VALUES ($1, $2, $3, NOW())`,
		user, org, role); err != nil {
		t.Fatalf("membership: %v", err)
	}

	// * One tracker pageview, sent as a browser sends it, stored in ClickHouse.
	body := fmt.Sprintf(`{"domain":%q,"url":"https://%s/","title":"Home","referrer":"https://www.google.com/","screen":{"width":1512,"height":982},"language":"en-US","timezone":"Europe/Brussels","hs":15}`, domain, domain)
	req, _ := http.NewRequest(http.MethodPost, base+"/api/v1/events", strings.NewReader(body))
	for k, v := range map[string]string{
		"Content-Type": "application/json", "Origin": "https://" + domain, "Referer": "https://" + domain + "/",
		"User-Agent": "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/129.0.0.0 Safari/537.36",
		"Accept":     "*/*", "Accept-Language": "en-US,en;q=0.9", "Accept-Encoding": "gzip, deflate, br, zstd",
		"Sec-Fetch-Site": "cross-site", "Sec-Fetch-Mode": "cors", "Sec-Fetch-Dest": "empty",
		"sec-ch-ua":        `"Google Chrome";v="129", "Not=A?Brand";v="8", "Chromium";v="129"`,
		"sec-ch-ua-mobile": "?0", "sec-ch-ua-platform": `"macOS"`,
	} {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("POST /api/v1/events: %d, want 202\n%s", resp.StatusCode, out.String())
	}
	ceBootWait(t, 30*time.Second, "the pageview to land in pulse.events", func() error {
		var n int
		if err := ch.QueryRowContext(ctx, `SELECT count() FROM pulse.events WHERE site_id = {s:UUID}`, chdriver.Named("s", site)).Scan(&n); err != nil {
			return err
		}
		if n != 1 {
			return fmt.Errorf("%d rows", n)
		}
		return nil
	}, out)

	// * The dashboard API counts it, for the member signed in above: the edition's access token passes the same
	// * check as Ciphera ID's.
	token := login.AccessToken
	var stats struct {
		Pageviews int `json:"pageviews"`
		Visitors  int `json:"visitors"`
	}
	// * Every 2 s: the route allows 60 requests a minute for one person.
	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(2 * time.Second) {
		req, _ := http.NewRequest(http.MethodGet, base+"/api/v1/sites/"+site+"/stats?period=today", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("X-Pulse-Team", org)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			t.Fatalf("GET /stats: %d %s: the session token or the team membership was refused\n%s", resp.StatusCode, b, out.String())
		}
		if resp.StatusCode == http.StatusOK {
			if err := json.Unmarshal(b, &stats); err != nil {
				t.Fatalf("GET /stats: %v\n%s", err, b)
			}
			if stats.Pageviews > 0 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("GET /stats: %d %s; want the pageview counted within 60 s\n%s", resp.StatusCode, b, out.String())
		}
	}
	if stats.Pageviews != 1 || stats.Visitors != 1 {
		t.Fatalf("GET /stats: %d pageviews, %d visitors; want 1 and 1", stats.Pageviews, stats.Visitors)
	}
	// * A range past the raw read's 745 h reads the per-day state the server builds itself (community.go
	// * startDayState): it answers, and counts the same pageview. Before the builder ran inside the server, a fresh
	// * Community Edition answered 422 for every range past 25 h.
	yearAgo, today := time.Now().UTC().AddDate(0, 0, -364).Format(time.DateOnly), time.Now().UTC().Format(time.DateOnly)
	for _, period := range []string{"period=year", "start_date=" + yearAgo + "&end_date=" + today} {
		var long struct {
			Pageviews int `json:"pageviews"`
		}
		for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(2 * time.Second) {
			req, _ := http.NewRequest(http.MethodGet, base+"/api/v1/sites/"+site+"/stats?"+period, nil)
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("X-Pulse-Team", org)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			b, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				if err := json.Unmarshal(b, &long); err != nil {
					t.Fatalf("GET /stats?%s: %v\n%s", period, err, b)
				}
				if long.Pageviews == 1 {
					break
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("GET /stats?%s: %d %s; want 200 and the pageview within 60 s\n%s", period, resp.StatusCode, b, out.String())
			}
		}
	}

	// * A refresh replaces the refresh token; the one just replaced still answers within its grace, with an access
	// * token only. Signing out ends the session at once: its access token is refused (the session-ended mark) and
	// * so is its refresh token. The set-up's own session is another one and keeps working.
	var refreshed, grace ceBootTokens
	ceBootCall(t, out, http.MethodPost, base+"/api/v1/auth/refresh", "",
		map[string]string{"refresh_token": login.RefreshToken}, http.StatusOK, &refreshed)
	if refreshed.AccessToken == "" || refreshed.RefreshToken == "" || refreshed.RefreshToken == login.RefreshToken {
		t.Fatalf("POST /api/v1/auth/refresh: %+v; want a new access and a new refresh token", refreshed)
	}
	ceBootCall(t, out, http.MethodPost, base+"/api/v1/auth/refresh", "",
		map[string]string{"refresh_token": login.RefreshToken}, http.StatusOK, &grace)
	if grace.AccessToken == "" || grace.RefreshToken != "" {
		t.Fatalf("POST /api/v1/auth/refresh with the token just replaced: %+v; want an access token only", grace)
	}
	var me struct {
		ID    string `json:"id"`
		Email string `json:"email"`
	}
	ceBootCall(t, out, http.MethodGet, base+"/api/v1/auth/user/me", refreshed.AccessToken, nil, http.StatusOK, &me)
	if me.ID != user || me.Email != "admin@ce-boot.example" {
		t.Fatalf("GET /api/v1/auth/user/me: %+v", me)
	}
	ceBootCall(t, out, http.MethodPost, base+"/api/v1/auth/logout", refreshed.AccessToken, nil, http.StatusNoContent, nil)
	ceBootCall(t, out, http.MethodGet, base+"/api/v1/auth/user/me", refreshed.AccessToken, nil, http.StatusUnauthorized, nil)
	ceBootCall(t, out, http.MethodPost, base+"/api/v1/auth/refresh", "",
		map[string]string{"refresh_token": refreshed.RefreshToken}, http.StatusUnauthorized, nil)
	ceBootCall(t, out, http.MethodGet, base+"/api/v1/auth/user/me", setup.AccessToken, nil, http.StatusOK, nil)

	// * Two-step codes: set up from the QR code's secret, confirmed with a code, then asked for at sign-in. A code is
	// * good once; a recovery code signs in instead, once; turning them off asks for one of the two.
	var totp struct {
		Secret string `json:"secret"`
		QRCode string `json:"qr_code"`
	}
	ceBootCall(t, out, http.MethodPost, base+"/api/v1/auth/2fa/setup", setup.AccessToken, nil, http.StatusOK, &totp)
	if totp.Secret == "" || !strings.HasPrefix(totp.QRCode, "data:image/png;base64,") {
		t.Fatalf("POST /api/v1/auth/2fa/setup: %+v", totp)
	}
	code, err := ceauth.TOTPCodeAt(totp.Secret, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var enabled struct {
		RecoveryCodes []string `json:"recovery_codes"`
	}
	ceBootCall(t, out, http.MethodPost, base+"/api/v1/auth/2fa/verify", setup.AccessToken, map[string]string{"code": code},
		http.StatusOK, &enabled)
	if len(enabled.RecoveryCodes) != 10 {
		t.Fatalf("POST /api/v1/auth/2fa/verify: %d recovery codes, want 10", len(enabled.RecoveryCodes))
	}
	var meTOTP struct {
		TOTPEnabled bool `json:"totp_enabled"`
	}
	ceBootCall(t, out, http.MethodGet, base+"/api/v1/auth/user/me", setup.AccessToken, nil, http.StatusOK, &meTOTP)
	if !meTOTP.TOTPEnabled {
		t.Fatal("GET /api/v1/auth/user/me: totp_enabled is false after the code was confirmed")
	}
	var half struct {
		TwoFactorRequired bool   `json:"two_factor_required"`
		ChallengeToken    string `json:"challenge_token"`
		AccessToken       string `json:"access_token"`
	}
	signInHalf := func() {
		t.Helper()
		half = struct {
			TwoFactorRequired bool   `json:"two_factor_required"`
			ChallengeToken    string `json:"challenge_token"`
			AccessToken       string `json:"access_token"`
		}{}
		ceBootCall(t, out, http.MethodPost, base+"/api/v1/auth/login", "",
			map[string]string{"email": "admin@ce-boot.example", "password": password}, http.StatusOK, &half)
		if !half.TwoFactorRequired || half.ChallengeToken == "" || half.AccessToken != "" {
			t.Fatalf("POST /api/v1/auth/login with two-step codes on: %+v; want a challenge and no session", half)
		}
	}
	signInHalf()
	// * The code that turned them on was spent: refused.
	ceBootCall(t, out, http.MethodPost, base+"/api/v1/auth/login/2fa", "",
		map[string]string{"challenge_token": half.ChallengeToken, "code": code}, http.StatusUnauthorized, nil)
	var second ceBootTokens
	ceBootCall(t, out, http.MethodPost, base+"/api/v1/auth/login/2fa", "",
		map[string]string{"challenge_token": half.ChallengeToken, "recovery_code": strings.ToUpper(enabled.RecoveryCodes[0])},
		http.StatusOK, &second)
	if second.AccessToken == "" || second.User.ID != user {
		t.Fatalf("POST /api/v1/auth/login/2fa with a recovery code: %+v", second)
	}
	signInHalf()
	ceBootCall(t, out, http.MethodPost, base+"/api/v1/auth/login/2fa", "",
		map[string]string{"challenge_token": half.ChallengeToken, "recovery_code": enabled.RecoveryCodes[0]},
		http.StatusUnauthorized, nil)
	// * A session's token is no use as the half-way token, and the half-way token is no session.
	ceBootCall(t, out, http.MethodPost, base+"/api/v1/auth/login/2fa", "",
		map[string]string{"challenge_token": second.AccessToken, "recovery_code": enabled.RecoveryCodes[1]},
		http.StatusUnauthorized, nil)
	ceBootCall(t, out, http.MethodGet, base+"/api/v1/auth/user/me", half.ChallengeToken, nil, http.StatusUnauthorized, nil)
	ceBootCall(t, out, http.MethodPost, base+"/api/v1/auth/2fa/disable", second.AccessToken,
		map[string]string{"recovery_code": enabled.RecoveryCodes[1]}, http.StatusNoContent, nil)
	var plain ceBootTokens
	ceBootCall(t, out, http.MethodPost, base+"/api/v1/auth/login", "",
		map[string]string{"email": "admin@ce-boot.example", "password": password}, http.StatusOK, &plain)
	if plain.AccessToken == "" {
		t.Fatalf("POST /api/v1/auth/login after two-step codes were turned off: %+v; want a session at once", plain)
	}
	// * Passkeys: added after the password is asked again, named, renamed, used to sign in with no password or code,
	// * refused when its counter goes backwards or it cannot verify the person, removed after the password again.
	ceBootPasskeys(t, out, base, plain.AccessToken, password, user)

	// * The rest of the account: the sessions list, the profile, sign-up by invite, the password, and deleting an
	// * account through Pulse's own erasure.
	ceBootAccountsMore(t, out, pg, base, plain.AccessToken, password, user, org)

	// * The admin's command line, on the same database and Redis as the server.
	ceBootAdminTool(t, out, filepath.Join(bin, "pulse-admin"), env, base)

	// * The update notice, in every edition.
	ceBootUpdateNotice(t, out, pg, filepath.Join(bin, "pulse-admin"), env, base)

	// * The edition's email: in the paid edition, the emails every step above caused and the two flows that work
	// * through an emailed link (community_mail_test.go); in the free edition, that nothing was sent or kept, no email
	// * or Search route answers, an address changes at once, and the server's admin resets a password
	// * (community_nomail_test.go).
	mail.check(t, ceBootState{out: out, pg: pg, org: org, ownerRole: role, site: site, admin: user, bin: bin, env: env,
		base: base})

	if strings.Contains(out.String(), "code: 62") || strings.Contains(out.String(), "code: 47") {
		t.Errorf("a ClickHouse statement failed to parse or analyse:\n%s", out.String())
	}
	// * Code 60 is UNKNOWN_TABLE: something read a table before anything created it. On a fresh install every
	// * table a reader needs comes from clickhouse-schema, before the server starts (event_engagement's settle
	// * and orphan-sweep reads met it at boot until 08-12-2026).
	if strings.Contains(out.String(), "code: 60") {
		t.Errorf("a ClickHouse table was read before anything created it:\n%s", out.String())
	}
	// * Logged, not judged: an optional part the test does not run (the performance runner, a GeoIP database)
	// * may say so at ERROR, and the first runs of this test are where to read them.
	for _, line := range strings.Split(out.String(), "\n") {
		if strings.Contains(line, `"level":"ERROR"`) {
			t.Logf("server error line: %s", line)
		}
	}
}

// ceBootUpdateNotice checks the update notice (the daily check-in's answer, internal/ceping): for the server's admins
// only; nothing to show before an answer; then the newer release, marked as a security one. Two accounts of its own,
// made with pulse-admin: a member and an admin.
func ceBootUpdateNotice(t *testing.T, out *syncBuffer, pg *sql.DB, tool string, env []string, base string) {
	t.Helper()
	for _, step := range []struct {
		stdin string
		args  []string
	}{
		{"the notice member's password\n", []string{"create-user", "--email", "notice-member@ce-boot.example", "--name", "Notice member", "--password-stdin"}},
		{"the notice test's password\n", []string{"create-user", "--email", "notice@ce-boot.example", "--name", "Notice", "--password-stdin"}},
		{"", []string{"make-admin", "--email", "notice@ce-boot.example"}},
	} {
		cmd := exec.Command(tool, step.args...)
		cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}, env...)
		cmd.Stdin = strings.NewReader(step.stdin)
		if b, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("pulse-admin %s: %v\n%s", strings.Join(step.args, " "), err, b)
		}
	}
	signIn := func(email, password string) ceBootTokens {
		t.Helper()
		var tok ceBootTokens
		ceBootCall(t, out, http.MethodPost, base+"/api/v1/auth/login", "", map[string]string{"email": email, "password": password},
			http.StatusOK, &tok)
		return tok
	}
	member := signIn("notice-member@ce-boot.example", "the notice member's password")
	admin := signIn("notice@ce-boot.example", "the notice test's password")
	update := base + "/api/v1/ce/update"
	ceBootCall(t, out, http.MethodGet, update, member.AccessToken, nil, http.StatusForbidden, nil)
	var notice struct {
		Current   string `json:"current_version"`
		Latest    string `json:"latest_version"`
		Available bool   `json:"update_available"`
		Security  bool   `json:"security"`
		Release   string `json:"release_url"`
		ChecksOn  bool   `json:"checks_on"`
	}
	ceBootCall(t, out, http.MethodGet, update, admin.AccessToken, nil, http.StatusOK, &notice)
	if notice.Current != "1.2.0" || notice.Available || !notice.ChecksOn {
		t.Errorf("the update notice before any answer: %+v; want 1.2.0, nothing available, checks on", notice)
	}
	if _, err := pg.Exec(`UPDATE ce_install SET latest_version = '1.3.0', latest_is_security = TRUE,
		latest_release_url = 'https://github.com/ciphera-net/pulse-ce/releases/tag/v1.3.0', checked_at = now()`); err != nil {
		t.Fatal(err)
	}
	ceBootCall(t, out, http.MethodGet, update, admin.AccessToken, nil, http.StatusOK, &notice)
	if notice.Latest != "1.3.0" || !notice.Available || !notice.Security || notice.Release == "" {
		t.Errorf("the update notice after an answer naming 1.3.0: %+v", notice)
	}
}

// ceBootEdition is the edition's email under TestCommunityBoot: the settings it adds to the server's environment, and
// the check it runs once every other step is done (ceBootMailStart, in community_mail_test.go for the paid edition and
// community_nomail_test.go for the free one).
type ceBootEdition struct {
	env   []string
	check func(t *testing.T, s ceBootState)
}

// ceBootState is what the edition's last check needs of the running install: the server's log, the database, the
// install's team (with its owner role), site and first account (the server's admin), the folder of the built tools, the
// server's environment and its address.
type ceBootState struct {
	out                              *syncBuffer
	pg                               *sql.DB
	org, ownerRole, site, admin, bin string
	env                              []string
	base                             string
}

// ceBootRun runs one of the install's steps in dir, with only PATH, HOME and env, and fails the test on its error.
func ceBootRun(t *testing.T, dir string, env []string, name string, args ...string) {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}, env...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s %s: %v\n%s", filepath.Base(name), strings.Join(args, " "), err, out)
	}
}

// ceBootWait polls check every 250 ms until it returns nil, and fails the test with its last error after limit.
// A server log, when given, is printed with the failure.
func ceBootWait(t *testing.T, limit time.Duration, what string, check func() error, logs ...*syncBuffer) {
	t.Helper()
	var err error
	for deadline := time.Now().Add(limit); time.Now().Before(deadline); time.Sleep(250 * time.Millisecond) {
		if err = check(); err == nil {
			return
		}
	}
	var log string
	for _, l := range logs {
		log += "\n" + l.String()
	}
	t.Fatalf("waited %s for %s: %v%s", limit, what, err, log)
}

// ceBootTokens is what the accounts API answers a set-up, a sign-in and a refresh with.
type ceBootTokens struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	User         struct {
		ID              string `json:"id"`
		Email           string `json:"email"`
		IsInstanceAdmin bool   `json:"is_instance_admin"`
	} `json:"user"`
}

// ceBootCall sends one JSON call (with a bearer token when one is given), fails the test unless it answers want,
// and decodes the answer into into when it is not nil.
func ceBootCall(t *testing.T, out *syncBuffer, method, url, bearer string, body any, want int, into any) {
	t.Helper()
	ceBootSend(t, out, method, url, bearer, "", body, want, into)
}

// ceBootCallInTeam is ceBootCall for a route that acts in a team, which the dashboard names in X-Pulse-Team
// (internal/api/team_resolution.go).
func ceBootCallInTeam(t *testing.T, out *syncBuffer, method, url, bearer, team string, body any, want int, into any) {
	t.Helper()
	ceBootSend(t, out, method, url, bearer, team, body, want, into)
}

func ceBootSend(t *testing.T, out *syncBuffer, method, url, bearer, team string, body any, want int, into any) {
	t.Helper()
	headers := map[string]string{}
	if bearer != "" {
		headers["Authorization"] = "Bearer " + bearer
	}
	if team != "" {
		headers["X-Pulse-Team"] = team
	}
	ceBootSendHeaders(t, out, method, url, headers, body, want, into)
}

// ceBootSetupAddress finds the address the server logged at its start for the first account (internal/ceauth,
// LogSetupAddress), on the dashboard's address and the first run's own page, with the code communityBootEnv set
// (SETUP_CODE, 32 hex characters as setup.sh writes it). The dashboard's address is FRONTEND_URL: an install derives
// it from PUBLIC_URL, and this test sets it to a host of its own (ce-boot-app.example), so the two cannot be mistaken
// for each other. It waits a moment for the log to arrive through the pipe.
var ceBootSetupAddress = regexp.MustCompile(`"msg":"setup: this server has no account yet\. Open this address to ` +
	`create the first account","address":"https://ce-boot-app\.example/login\?code=([0-9a-f]{32})"`)

// ceBootSetupCode is the setup code in that address, which must be the one communityBootEnv set.
func ceBootSetupCode(t *testing.T, out *syncBuffer) string {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		if m := ceBootSetupAddress.FindStringSubmatch(out.String()); m != nil {
			if m[1] != ceBootSetupCodeSet {
				t.Fatalf("the logged address carries the code %q, not the SETUP_CODE that was set", m[1])
			}
			return m[1]
		}
		if time.Now().After(deadline) {
			t.Fatalf("the server did not log the address that creates the first account:\n%s", out.String())
		}
	}
}

// ceBootSendHeaders sends one call with these headers and checks its status, decoding the answer into into.
func ceBootSendHeaders(t *testing.T, out *syncBuffer, method, url string, headers map[string]string, body any, want int,
	into any) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		rd = strings.NewReader(string(b))
	}
	req, err := http.NewRequest(method, url, rd)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != want {
		t.Fatalf("%s %s: %d %s; want %d\n%s", method, url, resp.StatusCode, b, want, out.String())
	}
	if into != nil {
		if err := json.Unmarshal(b, into); err != nil {
			t.Fatalf("%s %s: %v\n%s", method, url, err, b)
		}
	}
}

// ceBootPasskeys runs the passkey flow against the server at base, for the person signed in with access (TestCommunityBoot).
func ceBootPasskeys(t *testing.T, out *syncBuffer, base, access, password, user string) {
	t.Helper()
	reauth := func(purpose string) string {
		t.Helper()
		var r struct {
			ReauthToken string `json:"reauth_token"`
		}
		ceBootCall(t, out, http.MethodPost, base+"/api/v1/auth/reauth", access,
			map[string]string{"password": password, "purpose": purpose}, http.StatusOK, &r)
		if r.ReauthToken == "" {
			t.Fatalf("POST /api/v1/auth/reauth (%s): no token", purpose)
		}
		return r.ReauthToken
	}
	type ceremony struct {
		SessionID        string          `json:"sessionId"`
		CreationOptions  json.RawMessage `json:"creationOptions"`
		AssertionOptions json.RawMessage `json:"assertionOptions"`
	}
	begin := func() ceremony {
		t.Helper()
		var c ceremony
		ceBootCall(t, out, http.MethodPost, base+"/api/v1/auth/webauthn/register/begin", access, nil, http.StatusOK, &c)
		if c.SessionID == "" || len(c.CreationOptions) == 0 {
			t.Fatalf("POST /api/v1/auth/webauthn/register/begin: %+v", c)
		}
		return c
	}
	key, err := passkeytest.New("https://analytics.ce-boot.example")
	if err != nil {
		t.Fatal(err)
	}

	ceBootCall(t, out, http.MethodPost, base+"/api/v1/auth/reauth", access,
		map[string]string{"password": "not the password at all", "purpose": "pky"}, http.StatusUnauthorized, nil)
	reg := begin()
	answer, err := key.Create(reg.CreationOptions)
	if err != nil {
		t.Fatal(err)
	}
	finish := func(token string, want int) {
		t.Helper()
		ceBootCall(t, out, http.MethodPost, base+"/api/v1/auth/webauthn/register/finish", access,
			map[string]any{"sessionId": reg.SessionID, "response": answer, "reauth_token": token, "display_name": "Test laptop"},
			want, nil)
	}
	// * A token minted to remove a passkey does not add one; the refused call leaves the prompt open.
	finish(reauth("pkr"), http.StatusUnauthorized)
	added := reauth("pky")
	finish(added, http.StatusOK)
	// * The same token a second time, on a new prompt: spent.
	reg = begin()
	finish(added, http.StatusUnauthorized)

	type listed struct {
		Credentials []struct {
			ID          string `json:"id"`
			DisplayName string `json:"display_name"`
		} `json:"credentials"`
	}
	var list listed
	ceBootCall(t, out, http.MethodGet, base+"/api/v1/auth/webauthn/credentials", access, nil, http.StatusOK, &list)
	if len(list.Credentials) != 1 || list.Credentials[0].ID != key.CredentialID() || list.Credentials[0].DisplayName != "Test laptop" {
		t.Fatalf("GET /api/v1/auth/webauthn/credentials: %+v; want the one passkey, named", list)
	}
	ceBootCall(t, out, http.MethodPatch, base+"/api/v1/auth/webauthn/credentials/"+key.CredentialID(), access,
		map[string]string{"display_name": "Work laptop"}, http.StatusOK, nil)
	ceBootCall(t, out, http.MethodGet, base+"/api/v1/auth/webauthn/credentials", access, nil, http.StatusOK, &list)
	if len(list.Credentials) != 1 || list.Credentials[0].DisplayName != "Work laptop" {
		t.Fatalf("after the rename: %+v", list)
	}

	signIn := func(want int) ceBootTokens {
		t.Helper()
		var c ceremony
		ceBootCall(t, out, http.MethodPost, base+"/api/v1/auth/webauthn/login/begin", "", nil, http.StatusOK, &c)
		got, err := key.Get(c.AssertionOptions)
		if err != nil {
			t.Fatal(err)
		}
		var tokens ceBootTokens
		var into any
		if want == http.StatusOK {
			into = &tokens
		}
		ceBootCall(t, out, http.MethodPost, base+"/api/v1/auth/webauthn/login/finish", "",
			map[string]any{"sessionId": c.SessionID, "response": got}, want, into)
		// * The prompt was used: the same answer again is refused.
		ceBootCall(t, out, http.MethodPost, base+"/api/v1/auth/webauthn/login/finish", "",
			map[string]any{"sessionId": c.SessionID, "response": got}, http.StatusBadRequest, nil)
		return tokens
	}
	byKey := signIn(http.StatusOK)
	if byKey.AccessToken == "" || byKey.RefreshToken == "" || byKey.User.ID != user {
		t.Fatalf("POST /api/v1/auth/webauthn/login/finish: %+v; want a session for %s", byKey, user)
	}
	ceBootCall(t, out, http.MethodGet, base+"/api/v1/auth/user/me", byKey.AccessToken, nil, http.StatusOK, nil)
	// * A copy of the key (its counter behind the server's) is refused; the key itself still signs in after.
	key.RewindCounter(0)
	signIn(http.StatusUnauthorized)
	key.RewindCounter(5)
	signIn(http.StatusOK)

	// * An authenticator that cannot verify the person is not added.
	weak, err := passkeytest.New("https://analytics.ce-boot.example")
	if err != nil {
		t.Fatal(err)
	}
	weak.NoUserVerification = true
	reg = begin()
	if answer, err = weak.Create(reg.CreationOptions); err != nil {
		t.Fatal(err)
	}
	finish(reauth("pky"), http.StatusBadRequest)

	ceBootCall(t, out, http.MethodDelete, base+"/api/v1/auth/webauthn/credentials/"+key.CredentialID(), access,
		map[string]string{"reauth_token": reauth("pky")}, http.StatusUnauthorized, nil)
	ceBootCall(t, out, http.MethodDelete, base+"/api/v1/auth/webauthn/credentials/"+key.CredentialID(), access,
		map[string]string{"reauth_token": reauth("pkr")}, http.StatusOK, nil)
	ceBootCall(t, out, http.MethodGet, base+"/api/v1/auth/webauthn/credentials", access, nil, http.StatusOK, &list)
	if len(list.Credentials) != 0 {
		t.Fatalf("after the removal: %+v", list)
	}
	signIn(http.StatusUnauthorized)
}

// ceBootAccountsMore runs the account settings' calls, sign-up by invite and account deletion against the server at
// base (TestCommunityBoot). access is a session of the admin, whose password is password; org is their team.
func ceBootAccountsMore(t *testing.T, out *syncBuffer, pg *sql.DB, base, access, password, user, org string) {
	t.Helper()
	auth := base + "/api/v1/auth"

	var devices struct {
		Devices []struct {
			ID        string `json:"id"`
			IsCurrent bool   `json:"is_current"`
		} `json:"devices"`
		CurrentDeviceKnown bool `json:"current_device_known"`
	}
	ceBootCall(t, out, http.MethodGet, auth+"/user/devices", access, nil, http.StatusOK, &devices)
	current := 0
	for _, d := range devices.Devices {
		if d.IsCurrent {
			current++
		}
	}
	if !devices.CurrentDeviceKnown || current != 1 {
		t.Fatalf("GET /api/v1/auth/user/devices: %+v; want this session marked, once", devices)
	}

	ceBootCall(t, out, http.MethodPut, auth+"/user/display-name", access, map[string]string{"display_name": "CE Boot Admin"}, http.StatusOK, nil)
	ceBootCall(t, out, http.MethodPut, auth+"/user/preferences", access,
		map[string]any{"email_notifications": map[string]bool{"login_alerts": false, "password_alerts": true}}, http.StatusBadRequest, nil)
	ceBootCall(t, out, http.MethodPut, auth+"/user/preferences", access,
		map[string]any{"email_notifications": map[string]bool{"login_alerts": false, "password_alerts": true, "two_factor_alerts": true}},
		http.StatusNoContent, nil)
	var me struct {
		DisplayName string `json:"display_name"`
		AvatarSeed  string `json:"avatar_seed"`
		Preferences struct {
			EmailNotifications struct {
				LoginAlerts bool `json:"login_alerts"`
			} `json:"email_notifications"`
		} `json:"preferences"`
	}
	ceBootCall(t, out, http.MethodGet, auth+"/user/me", access, nil, http.StatusOK, &me)
	if me.DisplayName != "CE Boot Admin" || me.Preferences.EmailNotifications.LoginAlerts {
		t.Fatalf("GET /api/v1/auth/user/me after the profile changes: %+v", me)
	}
	var seed struct {
		AvatarSeed string `json:"avatar_seed"`
	}
	ceBootCall(t, out, http.MethodPost, auth+"/user/avatar-seed", access, nil, http.StatusOK, &seed)
	if seed.AvatarSeed == "" || seed.AvatarSeed == me.AvatarSeed {
		t.Fatalf("POST /api/v1/auth/user/avatar-seed: %q, was %q", seed.AvatarSeed, me.AvatarSeed)
	}

	// * Sign-up by invite: a link for one person, used once.
	var link struct {
		Code string `json:"code"`
	}
	ceBootCall(t, out, http.MethodPost, base+"/api/v1/organizations/"+org+"/invite-links", access,
		map[string]any{"name": "Teammate", "role": "member", "max_uses": 1, "expires_in": "7d"}, http.StatusCreated, &link)
	if link.Code == "" {
		t.Fatal("POST /api/v1/organizations/:id/invite-links: no code")
	}
	// The team's audit log is a paid feature in the self-hosted editions (plan D12): the free edition mounts no route
	// for it, so the router answers 404 even to the team's admin (ceBootAuditStatus says what each edition answers).
	ceBootCallInTeam(t, out, http.MethodGet, base+"/api/audit", access, org, nil, ceBootAuditStatus, nil)
	// What's new reads the release notes shipped in the image (internal/whatsnew, edition_community.go): a list,
	// never the docs feed's "could not read the changelog" (502), and the release repository as its changelog.
	var whatsNew struct {
		Posts        []json.RawMessage `json:"posts"`
		ChangelogURL string            `json:"changelog_url"`
	}
	ceBootCallInTeam(t, out, http.MethodGet, base+"/api/v1/whats-new", access, org, nil, http.StatusOK, &whatsNew)
	if whatsNew.Posts == nil || whatsNew.ChangelogURL != "https://github.com/ciphera-net/pulse-ce/releases" {
		t.Fatalf("GET /api/v1/whats-new: %+v", whatsNew)
	}
	teammate := map[string]string{"name": "Teammate", "email": "teammate@ce-boot.example", "password": "another long password"}
	ceBootCall(t, out, http.MethodPost, auth+"/signup", "", teammate, http.StatusForbidden, nil)
	teammate["invite_code"] = "NOTACODE1234"
	ceBootCall(t, out, http.MethodPost, auth+"/signup", "", teammate, http.StatusNotFound, nil)
	teammate["invite_code"] = link.Code
	var joined ceBootTokens
	ceBootCall(t, out, http.MethodPost, auth+"/signup", "", teammate, http.StatusCreated, &joined)
	if joined.AccessToken == "" || joined.User.ID == "" || joined.User.ID == user {
		t.Fatalf("POST /api/v1/auth/signup with an invite: %+v", joined)
	}
	ceBootCall(t, out, http.MethodPost, base+"/api/v1/invite-links/"+link.Code+"/accept", joined.AccessToken,
		map[string]string{}, http.StatusOK, nil)
	teammate["email"] = "third@ce-boot.example"
	ceBootCall(t, out, http.MethodPost, auth+"/signup", "", teammate, http.StatusGone, nil)

	// * The team's people, plainly (internal/ceauth/people.go): names for every member, addresses only for an owner or
	// * admin, and a team the caller is not in answers the members route's 404.
	type ceBootPeople struct {
		People []struct {
			UserID      string `json:"user_id"`
			DisplayName string `json:"display_name"`
			Email       string `json:"email"`
		} `json:"people"`
		Addresses bool `json:"addresses"`
	}
	var asOwner, asMember ceBootPeople
	ceBootCall(t, out, http.MethodGet, base+"/api/v1/organizations/"+org+"/people", access, nil, http.StatusOK, &asOwner)
	ownerSees := map[string]string{}
	for _, p := range asOwner.People {
		ownerSees[p.UserID] = p.DisplayName + " <" + p.Email + ">"
	}
	if !asOwner.Addresses || ownerSees[joined.User.ID] != "Teammate <teammate@ce-boot.example>" ||
		!strings.HasSuffix(ownerSees[user], "<admin@ce-boot.example>") {
		t.Fatalf("GET /organizations/:id/people as the owner: %+v", asOwner)
	}
	ceBootCall(t, out, http.MethodGet, base+"/api/v1/organizations/"+org+"/people", joined.AccessToken, nil, http.StatusOK, &asMember)
	if asMember.Addresses || len(asMember.People) != len(asOwner.People) {
		t.Fatalf("GET /organizations/:id/people as a member: %+v", asMember)
	}
	for _, p := range asMember.People {
		if p.Email != "" {
			t.Fatalf("a member was sent %s's address", p.UserID)
		}
	}
	ceBootCall(t, out, http.MethodGet, base+"/api/v1/organizations/"+uuid.NewString()+"/people", access, nil, http.StatusNotFound, nil)

	// * The password: the current one is checked, a short one refused; after the change the old one stops working.
	newPassword := "a different long password"
	ceBootCall(t, out, http.MethodPut, auth+"/user/password", access,
		map[string]string{"current_password": "not the password at all", "new_password": newPassword}, http.StatusUnauthorized, nil)
	ceBootCall(t, out, http.MethodPut, auth+"/user/password", access,
		map[string]string{"current_password": password, "new_password": "short"}, http.StatusBadRequest, nil)
	ceBootCall(t, out, http.MethodPut, auth+"/user/password", access,
		map[string]string{"current_password": password, "new_password": newPassword}, http.StatusOK, nil)
	ceBootCall(t, out, http.MethodPost, auth+"/login", "",
		map[string]string{"email": "admin@ce-boot.example", "password": password}, http.StatusUnauthorized, nil)
	var admin ceBootTokens
	ceBootCall(t, out, http.MethodPost, auth+"/login", "",
		map[string]string{"email": "admin@ce-boot.example", "password": newPassword}, http.StatusOK, &admin)

	// * Deleting accounts: the server's only admin cannot; the teammate can, and Pulse's erasure removes their
	// * membership before the account goes.
	reauth := func(token, pw string) string {
		t.Helper()
		var r struct {
			ReauthToken string `json:"reauth_token"`
		}
		ceBootCall(t, out, http.MethodPost, auth+"/reauth", token, map[string]string{"password": pw, "purpose": "del"}, http.StatusOK, &r)
		return r.ReauthToken
	}
	ceBootCall(t, out, http.MethodDelete, auth+"/user", admin.AccessToken,
		map[string]any{"reauth_token": reauth(admin.AccessToken, newPassword), "delete_organizations": []string{}}, http.StatusConflict, nil)
	ceBootCall(t, out, http.MethodDelete, auth+"/user", joined.AccessToken,
		map[string]any{"reauth_token": "", "delete_organizations": []string{}}, http.StatusUnauthorized, nil)
	ceBootCall(t, out, http.MethodDelete, auth+"/user", joined.AccessToken,
		map[string]any{"reauth_token": reauth(joined.AccessToken, "another long password"), "delete_organizations": []string{}},
		http.StatusOK, nil)
	ceBootCall(t, out, http.MethodPost, auth+"/login", "",
		map[string]string{"email": "teammate@ce-boot.example", "password": "another long password"}, http.StatusUnauthorized, nil)
	var members int
	if err := pg.QueryRow(`SELECT count(*) FROM organization_members WHERE user_id = $1`, joined.User.ID).Scan(&members); err != nil {
		t.Fatal(err)
	}
	if members != 0 {
		t.Fatalf("the deleted teammate still has %d team membership(s)", members)
	}
}

// ceBootAdminTool runs pulse-admin against the install's database (TestCommunityBoot): an account made with a
// password from stdin, a generated password, admin rights given and taken (never the last admin's), and an account
// turned off and on, each proven by a sign-in at base.
func ceBootAdminTool(t *testing.T, out *syncBuffer, tool string, env []string, base string) {
	t.Helper()
	run := func(stdin string, wantOK bool, args ...string) string {
		t.Helper()
		cmd := exec.Command(tool, args...)
		cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}, env...)
		cmd.Stdin = strings.NewReader(stdin)
		b, err := cmd.CombinedOutput()
		if wantOK && err != nil {
			t.Fatalf("pulse-admin %s: %v\n%s", strings.Join(args, " "), err, b)
		}
		if !wantOK && err == nil {
			t.Fatalf("pulse-admin %s succeeded; want a refusal\n%s", strings.Join(args, " "), b)
		}
		return string(b)
	}
	signIn := func(email, password string, want int) {
		t.Helper()
		ceBootCall(t, out, http.MethodPost, base+"/api/v1/auth/login", "",
			map[string]string{"email": email, "password": password}, want, nil)
	}
	if list := run("", true, "list-users"); !strings.Contains(list, "admin@ce-boot.example") {
		t.Fatalf("pulse-admin list-users:\n%s", list)
	}
	run("an operator's long password\n", true, "create-user", "--email", "ops@ce-boot.example", "--name", "Ops", "--password-stdin")
	signIn("ops@ce-boot.example", "an operator's long password", http.StatusOK)
	run("", false, "create-user", "--email", "ops@ce-boot.example", "--name", "Ops again")

	reset := run("", true, "reset-password", "--email", "ops@ce-boot.example")
	var generated string
	for _, line := range strings.Split(reset, "\n") {
		if p, ok := strings.CutPrefix(line, "Password: "); ok {
			generated = strings.TrimSpace(p)
		}
	}
	if len(generated) != 20 {
		t.Fatalf("pulse-admin reset-password printed no generated password:\n%s", reset)
	}
	signIn("ops@ce-boot.example", "an operator's long password", http.StatusUnauthorized)
	signIn("ops@ce-boot.example", generated, http.StatusOK)

	run("", true, "make-admin", "--email", "ops@ce-boot.example")
	run("", true, "make-admin", "--revoke", "--email", "admin@ce-boot.example")
	// * ops is now the only admin: neither taking its rights nor turning it off is allowed.
	run("", false, "make-admin", "--revoke", "--email", "ops@ce-boot.example")
	run("", false, "disable", "--email", "ops@ce-boot.example")
	run("", true, "make-admin", "--email", "admin@ce-boot.example")
	run("", true, "disable", "--email", "ops@ce-boot.example")
	signIn("ops@ce-boot.example", generated, http.StatusForbidden)
	run("", true, "enable", "--email", "ops@ce-boot.example")
	signIn("ops@ce-boot.example", generated, http.StatusOK)
	run("", true, "remove-2fa", "--email", "ops@ce-boot.example")
	run("", true, "set-email", "--email", "ops@ce-boot.example", "--new-email", "operations@ce-boot.example")
	signIn("operations@ce-boot.example", generated, http.StatusOK)
	run("", false, "set-email", "--email", "operations@ce-boot.example", "--new-email", "admin@ce-boot.example")
	run("", false, "reset-password", "--email", "nobody@ce-boot.example")
}
