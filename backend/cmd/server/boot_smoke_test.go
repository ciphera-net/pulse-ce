package main

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	chdriver "github.com/ClickHouse/clickhouse-go/v2"
	"github.com/alicebob/miniredis/v2"
	"github.com/google/uuid"
	_ "github.com/lib/pq"

	"github.com/ciphera/pulse-backend/internal/identitykey"
)

// liveCutFlags are production's non-secret pulse-backend flags at the 11-10-2026 cut attempt
// (an internal note §4A.14), with INGEST_SHADOW dropped and the
// four cut flags added. Secrets and hosts are the test's own (TestBootSmokeIngestCut).
// Flags retired since then stay in the list (CH_READ_VISIT_ROLLUP, CH_READ_VISITORS_STATE,
// DASHBOARD_CH_RAW_ONLY, CH_READ_TRAFFIC_BASELINE): a deployment can still carry one, and the server
// must boot with a variable nothing reads.
var liveCutFlags = []string{
	"GOMEMLIMIT=1600MiB", "CERBERUS_POPULATION_MODE=off", "TRUSTED_PROXY_CIDRS=192.168.0.0/16",
	"CERBERUS_SILENCE_MODE=enforce", "CERBERUS_FORGED_SILENCE_MODE=enforce", "CERBERUS_LOCALE_SPRAY_MODE=enforce",
	"CERBERUS_VIEWPORT_BAND_MODE=enforce", "CERBERUS_CORROBORATOR_QUORUM_MODE=enforce", "CERBERUS_STANDING_COHORT_MODE=enforce",
	"CERBERUS_IMPOSSIBLE_VIEWPORT_MODE=off", "CERBERUS_FORGED_SEARCH_ORIGIN_MODE=off", "CERBERUS_DATACENTER_ORIGIN_MODE=enforce",
	"MCP_PUBLIC_BASE_URL=https://pulse-api.ciphera.net",
	"DB_MAX_OPEN_CONNS=12", "DB_MAX_IDLE_CONNS=12",
	"ROLLUP_WRITER_ENABLED=true", "CLICKHOUSE_DATABASE=pulse", "DASHBOARD_ENGINE=clickhouse", "DASHBOARD_CH_MAX_RANGE=745h",
	"DASHBOARD_CH_RAW_ONLY=false", "CLICKHOUSE_MAX_QUERY_MEMORY_BYTES=1500000000", "DASHBOARD_CH_TIMEOUT=30s",
	"CH_READ_EVENT_PROPERTIES=on", "CH_READ_BILLING_USAGE=on", "DASHBOARD_CH_DAYSTATE=on", "DAYSTATE_OPEN_DAY=on",
	"DASHBOARD_CH_SHARED_BUILD_ENABLED=true", "CH_READ_SERIES=on", "DASHBOARD_CH_WATERMARK_BUDGET=5s", "CH_READ_LISTS=on",
	"CH_READ_STATS=on", "CH_READ_CAMPAIGNS=on", "CH_READ_GOALS=on", "CH_READ_PUBLIC_API=on", "CH_READ_MCP=on",
	"CH_READ_EXPORT=on", "CH_READ_REPORTS=on", "CH_READ_PAGES_TABLE=on", "CH_READ_SITE_LIST=on", "CH_READ_FUNNELS=on",
	"CH_READ_VISITORS=on", "CH_READ_JOURNEYS=on", "CERBERUS_FIRST_PARTY_SEALS_MODE=shadow", "CH_READ_PATH_CARDINALITY=on",
	"CH_READ_PAGE_DAILY=on", "CH_READ_FUNNEL_DAILY=on", "CH_READ_VISIT_ROLLUP=on",
	"CH_READ_REALTIME=on", "CH_READ_DATA_WINDOW=on", "CH_READ_VISITORS_STATE=on", "CERBERUS_SESSION_HOLDS=on",
	"CH_READ_CERBERUS_RECONCILE=on", "CH_READ_PAGE_TRENDS=on", "CH_READ_PAGE_DECAY=on", "CH_READ_CERBERUS_SWEEPS=on",
	"CH_READ_CERBERUS_EVAL=on", "CH_READ_JOURNEYS_READ=on", "CH_READ_FUNNEL_ROLLUP=on", "CH_IMPORT_MIRROR=on",
	"CH_READ_IMPORTED=on", "INGEST_ENGAGEMENT=on", "CH_READ_IDENTITY_ANCHOR=on", "CH_READ_CERBERUS_MONITORING=on",
	"CH_READ_CERBERUS_SEED=on", "CH_READ_TRAFFIC_BASELINE=on", "CH_READ_CERBERUS_CONSOLE=on", "CH_READ_CERBERUS_POPULATION=on",
	// THE CUT
	"INGEST_TARGET=clickhouse", "CH_ENGAGEMENT_READ=join", "CH_READ_ROLLUP_DISCOVERY=on", "INGEST_DRIFT_SINCE=2026-10-12",
}

// bootSmokeHMACKey is the HMAC_KEY the booted server gets; the identity-key assertions derive
// the fingerprint it must report from it.
const bootSmokeHMACKey = "boot-smoke-hmac-key-0123456789abcdef0123"

// syncBuffer is the server's combined output, read while it runs.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *syncBuffer) String() string { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

// TestBootSmokeIngestCut boots the REAL server binary in cut mode (INGEST_TARGET=clickhouse,
// CH_ENGAGEMENT_READ=join, production's flag set) against the CI Postgres and ClickHouse, with the
// production-shaped ClickHouse users, and asserts what the 11-10-2026 production boot never reached:
// /health answers 200 within 30 s, both ingest lanes started, and an accepted pageview lands in
// ClickHouse pulse.events and not in Postgres `events`. It is what CI did not have when a worker's
// blocking Start loop, called without `go`, stopped the cut's first production boot before the
// listener.
//
// Env (cdc-test.yml chdash-equivalence): DATABASE_URL (migrated), TEST_CLICKHOUSE_ADDR, the
// pulse_dashboard login (CLICKHOUSE_USERNAME/PASSWORD), the writer and ingest logins
// (CLICKHOUSE_TEST_PAGE_DAILY_WRITER_*, CLICKHOUSE_TEST_INGEST_WRITER_*), and the admin login
// (CLICKHOUSE_TEST_WRITER_*) for the assertions. Redis is an in-process miniredis.
//
// Mutation check: drop the `go` in front of retention.NewEventDeletionWorker(…).Start(workerCtx) in
// main.go and /health never answers (the boot watchdog then exits the server and this fails on its
// FATAL line).
func TestBootSmokeIngestCut(t *testing.T) { bootSmokeIngestCut(t, false) }

// TestBootIngestCutWithoutPostgresEvents is TestBootSmokeIngestCut against a database of its own in
// which `events` and its partition functions are DROPPED, as production will drop them (Phase 4
// §4A.15): the real binary in cut mode boots, runs every worker's first pass, ingests a pageview, and
// purges an expired soft-deleted site, and no log line says the table or a partition function is
// missing. It is the end-to-end half of TestCutTouchesNoPostgresEvents: main's own wiring, not the
// test's mirror of it.
//
// Mutation check: the soft-delete purger deleting from `events` under the cut fails it on its log line
// (and the site is never purged).
func TestBootIngestCutWithoutPostgresEvents(t *testing.T) { bootSmokeIngestCut(t, true) }

// touchedDroppedEvents matches a log line about the dropped table or its partition functions.
var touchedDroppedEvents = regexp.MustCompile(`relation \\?"events(_y\d+m\d+)?\\?" does not exist|create_monthly_partition\(|drop_expired_partitions\(|\bevents_y\d+m\d+`)

func bootSmokeIngestCut(t *testing.T, dropEvents bool) {
	if testing.Short() {
		t.Skip("boots the real server binary; not in -short")
	}
	need := func(k string) string {
		v := os.Getenv(k)
		if v == "" {
			t.Skipf("%s not set; skipping the cut boot smoke test", k)
		}
		return v
	}
	pgURL, chAddr := need("DATABASE_URL"), need("TEST_CLICKHOUSE_ADDR")
	if dropEvents {
		pgURL = freshDatabaseWithoutEvents(t, pgURL)
	}
	dashUser, writerUser, ingestUser, adminUser := need("CLICKHOUSE_USERNAME"), need("CLICKHOUSE_TEST_PAGE_DAILY_WRITER_USERNAME"),
		need("CLICKHOUSE_TEST_INGEST_WRITER_USERNAME"), need("CLICKHOUSE_TEST_WRITER_USERNAME")

	bin := filepath.Join(t.TempDir(), "server")
	build := exec.Command("go", "build", "-o", bin, ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build ./cmd/server: %v\n%s", err, out)
	}
	rds := miniredis.RunT(t)

	// A site to send a pageview to.
	pg, err := sql.Open("postgres", pgURL)
	if err != nil {
		t.Fatal(err)
	}
	defer pg.Close()
	site, domain := uuid.NewString(), "boot-smoke-"+uuid.NewString()[:8]+".example"
	if _, err := pg.Exec(`INSERT INTO sites (id, user_id, domain, name, slug) VALUES ($1, $2, $3, 'Boot smoke', $3)`, site, uuid.NewString(), domain); err != nil {
		t.Fatalf("seed site: %v", err)
	}
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM sites WHERE id = $1`, site) })
	expired := uuid.NewString()
	if dropEvents {
		// * A site soft-deleted eight days ago: the soft-delete purger's first pass (at boot) purges it.
		if _, err := pg.Exec(`INSERT INTO sites (id, user_id, domain, name, slug, deleted_at) VALUES ($1, $2, $3, 'Expired', $3, now() - interval '8 days')`,
			expired, uuid.NewString(), "expired-"+expired[:8]+".example"); err != nil {
			t.Fatalf("seed an expired site: %v", err)
		}
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	cmd := exec.Command(bin)
	cmd.Env = append([]string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "ENV=production", fmt.Sprintf("PORT=%d", port),
		"DATABASE_URL=" + pgURL, "REDIS_URL=redis://" + rds.Addr() + "/0",
		"CLICKHOUSE_ADDR=" + chAddr, "CLICKHOUSE_USERNAME=" + dashUser, "CLICKHOUSE_PASSWORD=" + os.Getenv("CLICKHOUSE_PASSWORD"),
		"CLICKHOUSE_WRITER_USERNAME=" + writerUser, "CLICKHOUSE_WRITER_PASSWORD=" + os.Getenv("CLICKHOUSE_TEST_PAGE_DAILY_WRITER_PASSWORD"),
		"CLICKHOUSE_INGEST_USERNAME=" + ingestUser, "CLICKHOUSE_INGEST_PASSWORD=" + os.Getenv("CLICKHOUSE_TEST_INGEST_WRITER_PASSWORD"),
		"JWT_SECRET=boot-smoke-jwt-secret-0123456789abcdef0123", "HMAC_KEY=" + bootSmokeHMACKey,
		"ENCRYPTION_KEY=0123456789abcdef0123456789abcdef", "IDENTITY_HASH_SECRET=boot-smoke-identity-hash-0123456789abcdef",
		"INVITE_LINK_HMAC_KEY=ERERERERERERERERERERERERERERERERERERERERERE=", "INVITE_LINK_ENCRYPTION_KEY=IiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiIiI=",
		"CORS_ORIGIN=http://localhost:3000", "FRONTEND_URL=http://localhost:3000", "PULSE_APP_URL=http://localhost",
		"LIGHTHOUSE_RUNNER_URL=http://127.0.0.1:1", "LIGHTHOUSE_RUNNER_TOKEN=boot-smoke",
		"IRIS_URL=http://127.0.0.1:1", "IRIS_INTERNAL_SECRET=boot-smoke", "BOOT_DEADLINE=25s",
		// OPS-27: an UNREACHABLE Unleash must not stop the boot (every flag falls back to off).
		"UNLEASH_URL=http://127.0.0.1:1/api", "UNLEASH_API_TOKEN=default:production.boot-smoke",
		"GA4_GOOGLE_CLIENT_ID=boot-smoke-ga4-client", "GA4_GOOGLE_CLIENT_SECRET=boot-smoke-ga4-secret",
		// * INFRA-96: the server refuses to start without a trace endpoint. Production sets one, so
		// * the smoke boot does too (tracing ON, as in production); nothing listens there, so every
		// * export fails and is logged at most once a minute, a line no assertion below matches.
		"OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:1",
	}, liveCutFlags...)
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
	healthy := false
	for !healthy && time.Since(started) < 30*time.Second {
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
	if !healthy {
		t.Fatalf("/health did not answer 200 within 30 s of start in cut mode:\n%s", out.String())
	}
	t.Logf("/health 200 after %s", time.Since(started).Round(10*time.Millisecond))
	for _, want := range []string{`tracing enabled`, `"target":"events"`, `"target":"event_engagement"`, `ingest cut ON`, `pulse backend server starting`} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("boot log lacks %q", want)
		}
	}
	// * PUL-37: main's own wiring of the identity day keys, which the unit tests can only mirror:
	// * the store meets the other pods in Redis (a per-process store would give each replica its own
	// * ids), and its eviction loop runs (without it no key is ever deleted at its day's end). The
	// * metric is the level signal PulseIdentityDayKeysNotShared watches.
	// * The fingerprint must be the one HMAC_KEY gives: a store built with no secret wraps under a
	// * random per-process key, still logs store=redis, and every replica would then write under
	// * its own Redis names.
	fp := identitykey.Fingerprint([]byte(bootSmokeHMACKey))
	for _, want := range []*regexp.Regexp{
		regexp.MustCompile(`"msg":"identity day keys ready","store":"redis","wrap_fingerprint":"` + fp + `"`),
		regexp.MustCompile(`"msg":"identity day keys: eviction and reconcile loop running".*"redis":true`),
	} {
		if !want.MatchString(out.String()) {
			t.Errorf("boot log lacks %s", want)
		}
	}
	if strings.Contains(out.String(), "HMAC_KEY is empty") {
		t.Error("the identity-key store booted without HMAC_KEY")
	}
	if resp, err := http.Get(base + "/metrics"); err != nil {
		t.Errorf("GET /metrics: %v", err)
	} else {
		var b bytes.Buffer
		_, _ = b.ReadFrom(resp.Body)
		_ = resp.Body.Close()
		if !regexp.MustCompile(`(?m)^pulse_identity_daykey_store\{fingerprint="`+fp+`",store="redis"\} 1$`).Match(b.Bytes()) ||
			strings.Contains(b.String(), `store="local"`) {
			t.Errorf("/metrics does not show one Redis-backed identity-key store and no local one:\n%s",
				regexp.MustCompile(`(?m)^pulse_identity_daykey_store.*$`).FindAllString(b.String(), -1))
		}
	}

	// One accepted pageview: ClickHouse pulse.events, never Postgres `events`.
	body := fmt.Sprintf(`{"domain":%q,"url":"https://%s/smoke","title":"Smoke","referrer":"https://www.google.com/","screen":{"width":1512,"height":982},"language":"en-US","timezone":"Europe/Brussels","hs":15}`, domain, domain)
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
		t.Fatalf("POST /api/v1/events: %d, want 202", resp.StatusCode)
	}
	ch := chdriver.OpenDB(&chdriver.Options{Addr: []string{chAddr},
		Auth: chdriver.Auth{Database: "pulse", Username: adminUser, Password: os.Getenv("CLICKHOUSE_TEST_WRITER_PASSWORD")}})
	defer ch.Close()
	var chRows, pgRows, quarantined int
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		if err := ch.QueryRowContext(context.Background(), `SELECT count() FROM pulse.events WHERE site_id = {s:UUID}`, chdriver.Named("s", site)).Scan(&chRows); err != nil {
			t.Fatal(err)
		}
		if chRows > 0 {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	if !dropEvents {
		_ = pg.QueryRow(`SELECT count(*) FROM events WHERE site_id = $1`, site).Scan(&pgRows)
	}
	_ = pg.QueryRow(`SELECT count(*) FROM quarantined_events WHERE site_id = $1`, site).Scan(&quarantined)
	if chRows != 1 || pgRows != 0 {
		t.Fatalf("after one accepted pageview: ClickHouse pulse.events=%d, Postgres events=%d, quarantined=%d; want 1, 0, 0\n%s", chRows, pgRows, quarantined, out.String())
	}
	if strings.Contains(out.String(), "code: 62") || strings.Contains(out.String(), "code: 47") {
		t.Errorf("a ClickHouse statement failed to parse or analyse during boot:\n%s", out.String())
	}
	if !dropEvents {
		return
	}
	// * The boot passes that act on stored events: the soft-delete purge (the expired site goes) and
	// * partition maintenance (logged when it completes).
	for deadline := time.Now().Add(30 * time.Second); ; {
		var left int
		_ = pg.QueryRow(`SELECT count(*) FROM sites WHERE id = $1`, expired).Scan(&left)
		if left == 0 && strings.Contains(out.String(), "partition maintenance completed") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("within 30 s of the pageview the expired site was not purged (%d left) or partition maintenance did not complete:\n%s", left, out.String())
		}
		time.Sleep(250 * time.Millisecond)
	}
	time.Sleep(3 * time.Second) // the evaluator's boot passes and the holds carrier's drains, a few more ticks
	var touched []string
	for _, line := range strings.Split(out.String(), "\n") {
		if touchedDroppedEvents.MatchString(line) {
			touched = append(touched, line)
		}
	}
	if len(touched) > 0 {
		t.Fatalf("with Postgres `events` dropped, the server under the cut touched it:\n%s", strings.Join(touched, "\n"))
	}
}
