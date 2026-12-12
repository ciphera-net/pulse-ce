package ingestch

import (
	"context"
	"net"
	"os"
	"os/exec"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	chdriver "github.com/ClickHouse/clickhouse-go/v2/lib/driver"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// The DB-backed tests in this package need a migrated Postgres (TEST_DATABASE_URL, for the events the
// eventbuffer commits and for ingest_spool) and ClickHouse (TEST_CLICKHOUSE_ADDR) reached three ways:
// as the INGEST identity with its production profile and ONLY its grants
// (CLICKHOUSE_TEST_INGEST_WRITER_USERNAME/_PASSWORD = pulse_ingest — .woodpecker/cdc-test.yml creates
// the user, the profile and the GRANTs exactly as production, design §4A.14), which every lane, marker,
// freshness row, drain and key lookup below runs as; as the WRITER identity for the one maintenance
// write this package carries, the quarantine restore (CLICKHOUSE_TEST_EVENTSTORE_WRITER_USERNAME/
// _PASSWORD = pulse_backend_writer, maintenanceWriter); and as the unrestricted test login for reading
// the result back (CLICKHOUSE_TEST_WRITER_USERNAME/_PASSWORD). They run in cdc-test.yml's
// chdash-equivalence step, named in its selector files.

type chEnv struct {
	addr       string
	user, pass string // the writer identity under test
	admin      chdriver.Conn
}

func requireCH(t *testing.T) chEnv {
	t.Helper()
	addr := os.Getenv("TEST_CLICKHOUSE_ADDR")
	user, pass := os.Getenv("CLICKHOUSE_TEST_INGEST_WRITER_USERNAME"), os.Getenv("CLICKHOUSE_TEST_INGEST_WRITER_PASSWORD")
	adminUser, adminPass := os.Getenv("CLICKHOUSE_TEST_WRITER_USERNAME"), os.Getenv("CLICKHOUSE_TEST_WRITER_PASSWORD")
	if addr == "" || user == "" || adminUser == "" {
		t.Skip("TEST_CLICKHOUSE_ADDR / CLICKHOUSE_TEST_INGEST_WRITER_USERNAME / CLICKHOUSE_TEST_WRITER_USERNAME not set; skipping")
	}
	admin, err := clickhouse.Open(&clickhouse.Options{
		Addr: []string{addr},
		Auth: clickhouse.Auth{Database: "pulse", Username: adminUser, Password: adminPass},
	})
	if err != nil {
		t.Fatalf("open admin clickhouse: %v", err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	return chEnv{addr: addr, user: user, pass: pass, admin: admin}
}

// maintenanceWriter opens a Writer as the WRITER identity, the way cmd/server opens the quarantine
// restore's (restoreWriterConfig): the restore is maintenance and never runs on the ingest identity.
func maintenanceWriter(t *testing.T, env chEnv) *Writer {
	t.Helper()
	user, pass := os.Getenv("CLICKHOUSE_TEST_EVENTSTORE_WRITER_USERNAME"), os.Getenv("CLICKHOUSE_TEST_EVENTSTORE_WRITER_PASSWORD")
	if user == "" {
		t.Fatal("CLICKHOUSE_TEST_EVENTSTORE_WRITER_USERNAME is unset: the restore must run as the writer identity, never the ingest one or the admin login")
	}
	if user == env.user {
		t.Fatalf("the writer identity and the ingest identity are both %q: the tests could not tell a misrouted statement apart", user)
	}
	w, err := OpenWriter(WriterConfig{
		Addr: []string{env.addr}, Database: "pulse", Username: user, Password: pass,
		DialTimeout: 10 * time.Second, MaxOpenConns: 2, Cut: true,
	})
	if err != nil {
		t.Fatalf("OpenWriter as the writer identity: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })
	return w
}

// openWriter opens the ingest identity against addr (the real server or a proxy in front of it) and
// applies the schema as that identity, as cmd/server does at boot.
func openWriter(t *testing.T, env chEnv, addr string) *Writer {
	t.Helper()
	w, err := OpenWriter(WriterConfig{
		Addr: []string{addr}, Database: "pulse", Username: env.user, Password: env.pass,
		DialTimeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("OpenWriter: %v", err)
	}
	t.Cleanup(func() { _ = w.Close() })
	return w
}

// pgSetup opens the test Postgres, makes sure this month's events partition exists, seeds a site and
// empties ingest_spool's shadow target (the spool is shared by every test in the package).
func pgSetup(t *testing.T) (*database.Client, string) {
	t.Helper()
	c := dbtesting.OpenDB(t)
	if _, err := c.DB().Exec(`SELECT create_monthly_partition(0)`); err != nil {
		t.Fatalf("create current-month partition: %v", err)
	}
	site := dbtesting.SeedSite(t, c, dbtesting.SeedOrg(t, c)).ID
	clearSpool(t, c)
	t.Cleanup(func() {
		_, _ = c.DB().Exec(`DELETE FROM events WHERE site_id = $1`, site)
		clearSpool(t, c)
	})
	return c, site
}

func clearSpool(t *testing.T, c *database.Client) {
	t.Helper()
	if _, err := c.DB().Exec(`DELETE FROM ingest_spool WHERE target = $1`, TargetShadow); err != nil {
		t.Fatalf("clear ingest_spool: %v", err)
	}
}

func spoolBatches(t *testing.T, c *database.Client) int {
	t.Helper()
	var n int
	if err := c.DB().QueryRow(`SELECT count(*) FROM ingest_spool WHERE target = $1`, TargetShadow).Scan(&n); err != nil {
		t.Fatalf("count ingest_spool: %v", err)
	}
	return n
}

func newEvents(site string, n int) []*database.Event {
	now := time.Now()
	out := make([]*database.Event, n)
	for i := range out {
		out[i] = &database.Event{ID: uuid.New().String(), SiteID: site, SessionID: uuid.New().String(),
			EventName: "pageview", Path: "/p", DeviceType: "desktop", Timestamp: now, CreatedAt: now}
	}
	return out
}

func rowsOf(events []*database.Event) []Row {
	out := make([]Row, len(events))
	for i, e := range events {
		out[i] = FromEvent(e)
	}
	return out
}

// pgIDs is the sorted id set Postgres holds for site.
func pgIDs(t *testing.T, c *database.Client, site string) []string {
	t.Helper()
	rows, err := c.DB().Query(`SELECT id::text FROM events WHERE site_id = $1 ORDER BY 1`, site)
	if err != nil {
		t.Fatalf("pg ids: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		out = append(out, id)
	}
	return out
}

// chFinalIDs is the sorted id list pulse.events_shadow FINAL returns for site (a duplicate would
// appear twice).
func chFinalIDs(t *testing.T, env chEnv, site string) []string {
	t.Helper()
	rows, err := env.admin.Query(context.Background(),
		`SELECT toString(id) FROM events_shadow FINAL WHERE site_id = ? ORDER BY 1`, site)
	if err != nil {
		t.Fatalf("ch final ids: %v", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		out = append(out, id)
	}
	return out
}

// chPhysical returns the physical row count (every version, no FINAL) and the largest number of
// distinct _version values any one id carries.
func chPhysical(t *testing.T, env chEnv, site string) (rows uint64, maxVersions uint64) {
	t.Helper()
	ctx := context.Background()
	if err := env.admin.QueryRow(ctx, `SELECT count() FROM events_shadow WHERE site_id = ?`, site).Scan(&rows); err != nil {
		t.Fatalf("physical count: %v", err)
	}
	if err := env.admin.QueryRow(ctx,
		`SELECT max(v) FROM (SELECT uniqExact(_version) AS v FROM events_shadow WHERE site_id = ? GROUP BY id)`, site).Scan(&maxVersions); err != nil {
		t.Fatalf("versions per id: %v", err)
	}
	return rows, maxVersions
}

func idsOf(events []*database.Event) []string {
	out := make([]string, len(events))
	for i, e := range events {
		out[i] = e.ID
	}
	sort.Strings(out)
	return out
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %v waiting for %s", timeout, what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// lossCounters is everything that must not move: the shadow's own loss counter, and the ingest
// buffer's drop and loss counters (pulse_events_dropped_total, pulse_events_lost_total).
func lossCounters() float64 {
	total := testutil.ToFloat64(metrics.EventsDropped)
	for _, r := range []string{"rejected", "retry_full", "shutdown"} {
		total += testutil.ToFloat64(metrics.EventsLost.WithLabelValues(r))
	}
	for _, r := range []string{"queue_full", "hold_full", "shutdown", "panic"} {
		total += testutil.ToFloat64(metrics.IngestCHLost.WithLabelValues(TargetShadow, r))
	}
	return total
}

// fastLane shortens the lane's waits for a test, keeping every bound that a loaded host (CI, a busy
// laptop) can exceed generous: an insert or drain that merely runs slowly must not be mistaken for a
// failure, or a test of the healthy path would spool.
func fastLane(c LaneConfig) LaneConfig {
	if c.AttemptTimeout == 0 {
		c.AttemptTimeout = 30 * time.Second
	}
	if c.ProbeInterval == 0 {
		c.ProbeInterval = 500 * time.Millisecond
	}
	if c.RetryBase == 0 {
		c.RetryBase = 100 * time.Millisecond
	}
	if c.RetryMax == 0 {
		c.RetryMax = time.Second
	}
	if c.DrainPoll == 0 {
		c.DrainPoll = 300 * time.Millisecond
	}
	if c.StatsInterval == 0 {
		c.StatsInterval = 200 * time.Millisecond
	}
	if c.DrainAttemptTimeout == 0 {
		c.DrainAttemptTimeout = 30 * time.Second
	}
	return c
}

// --- a TCP proxy that can take ClickHouse away -----------------------------------------------------

// chProxy stands between the writer and ClickHouse so a test can do to the connection what a
// ClickHouse restart does: reset every open connection and refuse new ones (down), or accept new
// ones and never answer (hang: a node that is up at TCP level and wedged above it).
type chProxy struct {
	ln     net.Listener
	target string

	mu    sync.Mutex
	mode  int // 0 pass, 1 down, 2 hang
	conns map[net.Conn]struct{}
}

func startProxy(t *testing.T, target string) *chProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("proxy listen: %v", err)
	}
	p := &chProxy{ln: ln, target: target, conns: map[net.Conn]struct{}{}}
	go p.serve()
	t.Cleanup(func() {
		_ = ln.Close()
		p.killAll()
	})
	return p
}

func (p *chProxy) addr() string { return p.ln.Addr().String() }

func (p *chProxy) serve() {
	for {
		c, err := p.ln.Accept()
		if err != nil {
			return
		}
		p.mu.Lock()
		mode := p.mode
		if mode == 1 {
			p.mu.Unlock()
			if tc, ok := c.(*net.TCPConn); ok {
				_ = tc.SetLinger(0) // RST, as a closed port answers
			}
			_ = c.Close()
			continue
		}
		p.conns[c] = struct{}{}
		p.mu.Unlock()
		if mode == 2 {
			continue // held open, never forwarded, until killAll
		}
		go p.pipe(c)
	}
}

func (p *chProxy) pipe(c net.Conn) {
	up, err := net.DialTimeout("tcp", p.target, 2*time.Second)
	if err != nil {
		p.drop(c)
		return
	}
	p.mu.Lock()
	p.conns[up] = struct{}{}
	p.mu.Unlock()
	go func() { p.copy(up, c); p.drop(up); p.drop(c) }()
	p.copy(c, up)
	p.drop(c)
	p.drop(up)
}

// copy forwards src to dst, swallowing (never forwarding) whatever arrives while the proxy hangs.
func (p *chProxy) copy(dst, src net.Conn) {
	buf := make([]byte, 32*1024)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			p.mu.Lock()
			hanging := p.mode == 2
			p.mu.Unlock()
			if !hanging {
				if _, werr := dst.Write(buf[:n]); werr != nil {
					return
				}
			}
		}
		if err != nil {
			return
		}
	}
}

func (p *chProxy) drop(c net.Conn) {
	p.mu.Lock()
	delete(p.conns, c)
	p.mu.Unlock()
	_ = c.Close()
}

func (p *chProxy) killAll() {
	p.mu.Lock()
	conns := p.conns
	p.conns = map[net.Conn]struct{}{}
	p.mu.Unlock()
	for c := range conns {
		if tc, ok := c.(*net.TCPConn); ok {
			_ = tc.SetLinger(0)
		}
		_ = c.Close()
	}
}

// setMode switches the proxy and resets every connection it holds: the pass-through ones when
// ClickHouse goes away, and the never-answered ones when it comes back (a held connection would
// otherwise keep its insert waiting out the full attempt timeout).
func (p *chProxy) setMode(m int) {
	p.mu.Lock()
	p.mode = m
	p.mu.Unlock()
	p.killAll()
}

// setModeKeep switches the proxy WITHOUT resetting open connections: in hang mode (2) the bytes on
// an open connection stop being forwarded, so a pooled connection's next statement waits for an
// answer that never comes.
func (p *chProxy) setModeKeep(m int) {
	p.mu.Lock()
	p.mode = m
	p.mu.Unlock()
}

func (p *chProxy) down() { p.setMode(1) }
func (p *chProxy) hang() { p.setMode(2) }
func (p *chProxy) up()   { p.setMode(0) }

// outage takes ClickHouse away and returns the function that brings it back. With
// INGEST_TEST_CLICKHOUSE_CONTAINER set (a local run only: CI's ClickHouse is a shared service), it
// SIGKILLs that container and starts it again — the async-insert buffer in the server's memory dies
// with it, as in an OOM kill; otherwise it takes the proxy down.
func outage(t *testing.T, p *chProxy) (restore func()) {
	t.Helper()
	if name := os.Getenv("INGEST_TEST_CLICKHOUSE_CONTAINER"); name != "" {
		if out, err := exec.Command("docker", "kill", name).CombinedOutput(); err != nil {
			t.Fatalf("docker kill %s: %v: %s", name, err, out)
		}
		return func() {
			if out, err := exec.Command("docker", "start", name).CombinedOutput(); err != nil {
				t.Fatalf("docker start %s: %v: %s", name, err, out)
			}
			waitFor(t, 90*time.Second, "clickhouse answering after docker start", func() bool {
				conn, err := clickhouse.Open(&clickhouse.Options{Addr: []string{p.target},
					Auth:        clickhouse.Auth{Database: "pulse", Username: os.Getenv("CLICKHOUSE_TEST_WRITER_USERNAME"), Password: os.Getenv("CLICKHOUSE_TEST_WRITER_PASSWORD")},
					DialTimeout: time.Second})
				if err != nil {
					return false
				}
				defer conn.Close()
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				return conn.Exec(ctx, "SELECT 1 FROM events_shadow LIMIT 1") == nil
			})
		}
	}
	p.down()
	return p.up
}
