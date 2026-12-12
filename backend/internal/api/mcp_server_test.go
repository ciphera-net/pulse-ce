package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/ciphera/pulse-backend/internal/apikey"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/realtime"
	"github.com/gin-gonic/gin"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"
)

// ---------- fixtures ----------

// mcpTestStore answers every MCP read. It embeds the breakdown mock (which
// already records which query ran) and adds the list, stats and daily reads.
type mcpTestStore struct {
	mockBreakdownStore
	sites    []*database.Site
	stats    *database.Stats
	daily    []*database.DailyStat
	statsErr error
	// sightings is where the site's script ran while its visits were refused (get_install_status).
	sightings    []database.ScriptSighting
	sightingsErr error
}

func (m *mcpTestStore) ListScriptSightings(context.Context, string, time.Time) ([]database.ScriptSighting, error) {
	return m.sightings, m.sightingsErr
}

func (m *mcpTestStore) ListSitesByOrganizationID(context.Context, string) ([]*database.Site, error) {
	return m.sites, nil
}
func (m *mcpTestStore) GetStatsForDateRange(context.Context, string, time.Time, time.Time, string) (*database.Stats, error) {
	return m.stats, m.statsErr
}
func (m *mcpTestStore) GetFilteredStatsForDateRange(context.Context, string, time.Time, time.Time, []database.DimensionFilter) (*database.Stats, error) {
	return m.stats, m.statsErr
}
func (m *mcpTestStore) GetTimeSeriesStats(context.Context, string, time.Time, time.Time, string, []database.DimensionFilter, ...string) ([]*database.DailyStat, error) {
	return m.daily, nil
}

type mcpKeyStore struct {
	key *database.APIKey
	err error
}

func (s *mcpKeyStore) GetAPIKeyByHash(context.Context, []byte) (*database.APIKey, error) {
	if s.err != nil {
		return nil, s.err
	}
	if s.key == nil {
		return nil, database.ErrAPIKeyNotFound
	}
	return s.key, nil
}
func (s *mcpKeyStore) TouchAPIKeyLastUsed(context.Context, string) error { return nil }

type mcpUsageRecorder struct {
	mu   sync.Mutex
	rows []*database.APIKeyUsage
}

func (u *mcpUsageRecorder) InsertAPIKeyUsage(_ context.Context, row *database.APIKeyUsage) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.rows = append(u.rows, row)
	return nil
}
func (u *mcpUsageRecorder) wait(t *testing.T, n int) []*database.APIKeyUsage {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		u.mu.Lock()
		if len(u.rows) >= n {
			rows := append([]*database.APIKeyUsage(nil), u.rows...)
			u.mu.Unlock()
			return rows
		}
		u.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("expected %d usage rows", n)
	return nil
}

type fakeDocs struct{ results []mcpDocResult }

func (f fakeDocs) Search(context.Context, string) ([]mcpDocResult, error) { return f.results, nil }

type mcpEnv struct {
	srv   *httptest.Server
	token string
	store *mcpTestStore
	keys  *mcpKeyStore
	usage *mcpUsageRecorder
	redis *miniredis.Miniredis
	rt    *mockRealtime
}

func newMCPEnv(t *testing.T) *mcpEnv {
	t.Helper()
	return newMCPEnvWith(t, nil)
}

// newMCPEnvWith is newMCPEnv with its deps adjusted by edit before the server is mounted.
func newMCPEnvWith(t *testing.T, edit func(*MCPDeps)) *mcpEnv {
	t.Helper()
	gin.SetMode(gin.TestMode)
	token, _, _, _ := apikey.Generate(apikey.PrefixLive)
	org := testOrgA
	site := brusselsSite()
	other := &database.Site{ID: "22222222-0000-0000-0000-000000000002", OrganizationID: &org, Domain: "other.example", Name: "Other"}
	store := &mcpTestStore{mockBreakdownStore: mockBreakdownStore{site: site}, sites: []*database.Site{site, other}}
	key := liveKey() // scoped to testSiteA only
	mr := miniredis.RunT(t)
	env := &mcpEnv{token: token, store: store, keys: &mcpKeyStore{key: key}, usage: &mcpUsageRecorder{}, redis: mr, rt: &mockRealtime{}}

	r := gin.New()
	deps := MCPDeps{
		Store: store, Keys: env.keys, Redis: redis.NewClient(&redis.Options{Addr: mr.Addr()}),
		Quota: stubBilling{plan: "free"}, Usage: env.usage, Realtime: env.rt,
		Docs:    fakeDocs{results: []mcpDocResult{{Title: "Script Installation", URL: "https://docs.ciphera.net/pulse/script-installation", Excerpt: "The Pulse tracking script"}}},
		BaseURL: "https://pulse-api.ciphera.net", Version: "test",
	}
	if edit != nil {
		edit(&deps)
	}
	MountMCP(r, deps)
	env.srv = httptest.NewServer(r)
	t.Cleanup(env.srv.Close)
	return env
}

type bearer struct {
	token string
	base  http.RoundTripper
}

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return b.base.RoundTrip(r)
}

func (e *mcpEnv) session(t *testing.T) *mcp.ClientSession {
	t.Helper()
	c := mcp.NewClient(&mcp.Implementation{Name: "pulse-test", Version: "0"}, nil)
	s, err := c.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:   e.srv.URL + "/mcp",
		HTTPClient: &http.Client{Transport: bearer{token: e.token, base: http.DefaultTransport}},
	}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func callTool(t *testing.T, s *mcp.ClientSession, name string, args map[string]any) (*mcp.CallToolResult, map[string]any) {
	t.Helper()
	res, err := s.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("%s: protocol error: %v", name, err)
	}
	var out map[string]any
	if !res.IsError {
		raw, _ := json.Marshal(res.StructuredContent)
		_ = json.Unmarshal(raw, &out)
	}
	return res, out
}

func toolErrorText(res *mcp.CallToolResult) string {
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}

func rawMCP(t *testing.T, url, auth, body string, headers map[string]string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, url, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

// ---------- authentication ----------

// * Every credential failure is ONE answer — a 401 with the challenge and the
// * same body — whether the token is junk, unknown or revoked. A distinct
// * answer would tell a caller whether a token was ever real.
func TestMCPAuthFailuresAreIndistinguishable(t *testing.T) {
	env := newMCPEnv(t)
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	revoked := liveKey()
	now := time.Now()
	revoked.RevokedAt = &now

	var bodies []string
	for name, setup := range map[string]func() string{
		"no header":       func() string { return "" },
		"not bearer":      func() string { return "Basic " + env.token },
		"junk token":      func() string { return "Bearer nope" },
		"unknown key":     func() string { env.keys.key = nil; return "Bearer " + env.token },
		"revoked key":     func() string { env.keys.key = revoked; return "Bearer " + env.token },
		"grant (not yet)": func() string { return "Bearer pulse_at_abcdefghijklmnopqrstuvwxyz_abcdef" },
	} {
		auth := setup()
		resp := rawMCP(t, env.srv.URL+"/mcp", auth, body, nil)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s: status %d, want 401", name, resp.StatusCode)
		}
		if ch := resp.Header.Get("WWW-Authenticate"); !strings.HasPrefix(ch, "Bearer ") || !strings.Contains(ch, `scope="pulse:read"`) {
			t.Errorf("%s: challenge %q", name, ch)
		}
		b := make([]byte, 512)
		n, _ := resp.Body.Read(b)
		bodies = append(bodies, strings.TrimSpace(string(b[:n])))
		env.keys.key = liveKey()
	}
	for _, b := range bodies {
		if b != "no bearer token" && b != "invalid token" {
			t.Errorf("an auth failure body said more than it should: %q", b)
		}
	}
}

// * A lookup failure is not an auth failure: 500, and the body never carries
// * the underlying error text.
func TestMCPKeyLookupFailureLeaksNothing(t *testing.T) {
	env := newMCPEnv(t)
	env.keys.err = errors.New("pq: connection refused to 10.0.0.1:5432")
	resp := rawMCP(t, env.srv.URL+"/mcp", "Bearer "+env.token, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, nil)
	b := make([]byte, 512)
	n, _ := resp.Body.Read(b)
	if resp.StatusCode != http.StatusInternalServerError || strings.Contains(string(b[:n]), "10.0.0.1") || strings.Contains(string(b[:n]), "pq:") {
		t.Errorf("status %d body %q", resp.StatusCode, b[:n])
	}
}

// * Hosted assistants call from their servers and send no Origin; a browser
// * does. A key must never be usable from browser JavaScript.
func TestMCPRefusesABrowserOrigin(t *testing.T) {
	env := newMCPEnv(t)
	resp := rawMCP(t, env.srv.URL+"/mcp", "Bearer "+env.token, `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
		map[string]string{"Origin": "https://evil.example"})
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status %d, want 400", resp.StatusCode)
	}
}

// ---------- protocol ----------

// * Both lifecycles work over the edge-measured shape: a legacy initialize and
// * a 2026-07-28 request carrying the MCP headers (PULSE-38 proved they cross
// * Bunny unmodified).
func TestMCPServesLegacyAndCurrentProtocols(t *testing.T) {
	env := newMCPEnv(t)
	resp := rawMCP(t, env.srv.URL+"/mcp", "Bearer "+env.token,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"x","version":"0"}}}`, nil)
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		t.Errorf("legacy initialize: %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}

	body := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_sites","arguments":{},"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}}}`
	resp = rawMCP(t, env.srv.URL+"/mcp", "Bearer "+env.token, body, map[string]string{
		"MCP-Protocol-Version": "2026-07-28", "Mcp-Method": "tools/call", "Mcp-Name": "list_sites"})
	b := make([]byte, 4096)
	n, _ := resp.Body.Read(b)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(b[:n]), `"site_id"`) {
		t.Errorf("2026-07-28 tools/call: %d %s", resp.StatusCode, b[:n])
	}
}

func TestMCPToolsListIsTheContract(t *testing.T) {
	env := newMCPEnv(t)
	res, err := env.session(t).ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"list_sites", "get_stats", "get_daily_series", "get_breakdown", "get_realtime", "get_install_snippet", "get_install_status", "search_docs"}
	got := map[string]*mcp.Tool{}
	for _, tl := range res.Tools {
		got[tl.Name] = tl
	}
	if len(got) != len(want) {
		t.Errorf("tools = %v", got)
	}
	for _, name := range want {
		tl := got[name]
		if tl == nil {
			t.Errorf("missing tool %s", name)
			continue
		}
		if tl.Title == "" || tl.Annotations == nil || !tl.Annotations.ReadOnlyHint ||
			tl.Annotations.DestructiveHint == nil || *tl.Annotations.DestructiveHint || tl.OutputSchema == nil {
			t.Errorf("%s: title/annotations/outputSchema incomplete: %+v", name, tl.Annotations)
		}
		wantOpen := name == "search_docs"
		if tl.Annotations.OpenWorldHint == nil || *tl.Annotations.OpenWorldHint != wantOpen {
			t.Errorf("%s: openWorldHint should be %v", name, wantOpen)
		}
	}
	schema, _ := json.Marshal(got["get_breakdown"].InputSchema)
	for _, frag := range []string{`"utm_campaign"`, `"30d"`, `"maximum":100`} {
		if !strings.Contains(string(schema), frag) {
			t.Errorf("get_breakdown input schema lacks %s: %s", frag, schema)
		}
	}
	if strings.Contains(string(schema), `"city"`) {
		t.Error("city must not be a breakdown dimension")
	}
}

// ---------- tools ----------

func TestMCPListSitesIsScopedToTheKey(t *testing.T) {
	env := newMCPEnv(t)
	_, out := callTool(t, env.session(t), "list_sites", map[string]any{})
	sites, _ := out["sites"].([]any)
	if len(sites) != 1 || sites[0].(map[string]any)["site_id"] != testSiteA {
		t.Errorf("sites = %v (the key names only %s)", sites, testSiteA)
	}
	if acc, _ := out["access"].(map[string]any); acc["credential"] != "api_key" || acc["all_sites"] != false {
		t.Errorf("access = %v", out["access"])
	}
}

// * Out of scope and nonexistent are the same answer.
func TestMCPOutOfScopeSiteReadsAsNotFound(t *testing.T) {
	env := newMCPEnv(t)
	s := env.session(t)
	a, _ := callTool(t, s, "get_stats", map[string]any{"site_id": "22222222-0000-0000-0000-000000000002"})
	env.store.site = nil
	b, _ := callTool(t, s, "get_stats", map[string]any{"site_id": testSiteA})
	if !a.IsError || !b.IsError || toolErrorText(a) != toolErrorText(b) || !strings.Contains(toolErrorText(a), `"code":"site_not_found"`) {
		t.Errorf("out of scope %q vs missing %q", toolErrorText(a), toolErrorText(b))
	}
}

func TestMCPGetStatsNullIsNotZero(t *testing.T) {
	env := newMCPEnv(t)
	s := env.session(t)

	// * Unmeasured averages are null (REST froze 0; this contract does not).
	env.store.stats = &database.Stats{Visitors: 120, Pageviews: 300}
	_, out := callTool(t, s, "get_stats", map[string]any{"site_id": testSiteA, "period": "30d"})
	if out["visitors"] != float64(120) || out["bounce_rate"] != nil || out["suppressed"] != false {
		t.Errorf("unfiltered: %v", out)
	}
	if rng, _ := out["range"].(map[string]any); rng["period"] != "30d" || rng["timezone"] != "Europe/Brussels" {
		t.Errorf("range not echoed: %v", out["range"])
	}
}

// * A filtered slice under five visitors is published like any other (D8, 21-10-2026), and so is
// * an empty one: real numbers (real zeros for the empty slice, which the floor withheld too),
// * suppressed false and min_cell_size 0 (both keys stay, required by the output schema clients
// * cache), and the summary states the count. A store answer of nothing with no error is a tool
// * error, never a body of nulls.
// *
// * MUTATION CHECK: put the `< 5` withholding back in getStats, or only a zero-visitor branch, and
// * that slice comes back suppressed with null metrics.
func TestMCPGetStatsPublishesASmallFilteredSlice(t *testing.T) {
	env := newMCPEnv(t)
	s := env.session(t)

	for _, n := range []int{3, 0} {
		env.store.stats = &database.Stats{Visitors: n, Pageviews: 3 * n}
		res, out := callTool(t, s, "get_stats", map[string]any{"site_id": testSiteA, "filters": []string{"country==DE"}})
		if res.IsError || out["suppressed"] != false || out["min_cell_size"] != float64(0) ||
			out["visitors"] != float64(n) || out["pageviews"] != float64(3*n) {
			t.Errorf("a %d-visitor filtered slice: %v %s", n, out, toolErrorText(res))
		}
		if text := toolErrorText(res); !strings.Contains(text, fmt.Sprintf(": %d visitors", n)) || strings.Contains(text, "withheld") {
			t.Errorf("the summary must state the count of a %d-visitor slice: %s", n, text)
		}
	}

	env.store.stats = nil
	if res, _ := callTool(t, s, "get_stats", map[string]any{"site_id": testSiteA}); !res.IsError {
		t.Error("no stats and no error from the store must be a tool error, not a result")
	}
}

// * Every day keeps its averages, however small (D8, 21-10-2026); withheld_days, min_cell_size and
// * each day's metrics_withheld stay as required keys, at 0 and false.
// *
// * MUTATION CHECK: null a small day's averages again and the 3-visitor day loses its bounce rate.
func TestMCPGetDailySeriesKeepsSmallDays(t *testing.T) {
	env := newMCPEnv(t)
	br := 50.0
	day := func(d int, v int) *database.DailyStat {
		return &database.DailyStat{Date: time.Date(2026, 9, d, 0, 0, 0, 0, time.UTC), Visitors: v, Pageviews: v * 2, BounceRate: &br}
	}
	env.store.daily = []*database.DailyStat{day(1, 12), day(2, 3), day(3, 0)}
	_, out := callTool(t, env.session(t), "get_daily_series", map[string]any{"site_id": testSiteA, "period": "7d"})
	days, _ := out["days"].([]any)
	if len(days) != 3 || out["withheld_days"] != float64(0) || out["min_cell_size"] != float64(0) {
		t.Fatalf("out = %v", out)
	}
	for i, want := range []float64{12, 3, 0} {
		d := days[i].(map[string]any)
		if d["metrics_withheld"] != false || d["bounce_rate"] != 50.0 || d["visitors"] != want {
			t.Errorf("a %v-visitor day: %v", want, d)
		}
	}
}

// * Visitor-supplied values are cleaned and labelled; Pulse's own vocabulary
// * is labelled pulse; the summary never quotes a visitor-supplied value.
func TestMCPGetBreakdownLabelsAndCleansVisitorStrings(t *testing.T) {
	env := newMCPEnv(t)
	s := env.session(t)

	res, out := callTool(t, s, "get_breakdown", map[string]any{"site_id": testSiteA, "dimension": "utm_source"})
	rows, _ := out["rows"].([]any)
	if len(rows) != 1 || rows[0].(map[string]any)["source"] != "visitor-supplied" || env.store.gotUTMDim != "utm_source" {
		t.Fatalf("utm rows = %v", rows)
	}
	// * Only the SUMMARY block is checked: the JSON block legitimately carries
	// * the value inside its labelled {value, source} object.
	if summary := res.Content[0].(*mcp.TextContent).Text; strings.Contains(summary, "newsletter") {
		t.Errorf("the summary quoted a visitor-supplied value: %s", summary)
	}

	_, out = callTool(t, s, "get_breakdown", map[string]any{"site_id": testSiteA, "dimension": "country"})
	if row := out["rows"].([]any)[0].(map[string]any); row["source"] != "pulse" {
		t.Errorf("country row = %v", row)
	}

	res, _ = callTool(t, s, "get_breakdown", map[string]any{"site_id": testSiteA, "dimension": "city"})
	if !res.IsError {
		t.Error("city must be refused")
	}
}

// * A crafted path cannot reach the assistant carrying control, zero-width or
// * bidi characters, and is capped at 200 characters. Every page is listed whatever
// * its count (D8, 21-10-2026): withheld_pages, withheld_visitors and min_cell_size
// * stay, at 0.
func TestMCPRealtimeCleansAndListsEveryPath(t *testing.T) {
	env := newMCPEnv(t)
	env.rt.count = 9
	env.rt.pages = []realtime.PageVisitors{
		{Path: "/ok\u202e\x1b[31m page\u200b", Visitors: 6},
		{Path: "/checkout/confirm", Visitors: 2},
		{Path: "/" + strings.Repeat("a", 400), Visitors: 7},
	}
	_, out := callTool(t, env.session(t), "get_realtime", map[string]any{"site_id": testSiteA})
	pages, _ := out["top_pages"].([]any)
	if len(pages) != 3 || out["withheld_pages"] != float64(0) || out["withheld_visitors"] != float64(0) || out["min_cell_size"] != float64(0) {
		t.Fatalf("realtime = %v", out)
	}
	first := pages[0].(map[string]any)
	if first["value"] != "/ok[31m page" || first["source"] != "visitor-supplied" {
		t.Errorf("uncleaned path: %q", first["value"])
	}
	if small := pages[1].(map[string]any); small["value"] != "/checkout/confirm" || small["visitors"] != float64(2) {
		t.Errorf("the 2-visitor page: %v", small)
	}
	if v := pages[2].(map[string]any)["value"].(string); len([]rune(v)) != 200 || !strings.HasSuffix(v, "…") {
		t.Errorf("long path not capped: %d runes", len([]rune(v)))
	}
}

func TestMCPInstallSnippetAndDocs(t *testing.T) {
	env := newMCPEnv(t)
	s := env.session(t)
	_, out := callTool(t, s, "get_install_snippet", map[string]any{"site_id": testSiteA})
	if !strings.Contains(out["snippet"].(string), `src="https://js.ciphera.net/script.js"`) {
		t.Errorf("snippet = %v", out["snippet"])
	}
	_, out = callTool(t, s, "search_docs", map[string]any{"query": "install"})
	if r, _ := out["results"].([]any); len(r) != 1 {
		t.Errorf("docs = %v", out)
	}
}

// * The tag the connector hands out carries the site's own key, in the text of `snippet` and of the answer, and
// * the output has no field more than it had: an added field breaks every assistant that connected before the
// * deploy. A site read without a key, or with something that is not one, gets the tag as it always was.
// *
// * MUTATION CHECK: write the tag without the key and the first case goes red; write whatever the site's record
// * holds and the cases of a damaged key go red; add an output field for the key and the list of fields goes red.
func TestMCPInstallSnippetCarriesTheSitesKey(t *testing.T) {
	const plain = `<script defer data-domain="example.com" src="https://js.ciphera.net/script.js"></script>`
	const keyed = `<script defer data-domain="example.com" data-site-key="0123456789abcdef" src="https://js.ciphera.net/script.js"></script>`
	for _, tc := range []struct{ label, key, want string }{
		{"a site with its key", "0123456789abcdef", keyed},
		{"a site read without a key", "", plain},
		{"a key that is too short", "0123456789abcde", plain},
		{"a key in capitals", "0123456789ABCDEF", plain},
		{"a value that would leave the attribute", `0123456789" x="`, plain},
	} {
		env := newMCPEnv(t)
		env.store.site.Domain = "example.com"
		env.store.site.SiteKey = tc.key
		res, out := callTool(t, env.session(t), "get_install_snippet", map[string]any{"site_id": testSiteA})
		if got := out["snippet"]; got != tc.want {
			t.Errorf("%s: snippet = %v, want %s", tc.label, got, tc.want)
		}
		// The answer's words carry the same tag (its text blocks, read together), and no key the tag does not.
		text := toolErrorText(res)
		if !strings.Contains(text, ":\n"+tc.want) {
			t.Errorf("%s: the answer's text is %q; want the same tag in it", tc.label, text)
		}
		if tc.want == plain && strings.Contains(text, "site-key") {
			t.Errorf("%s: the answer's text names a key the tag does not carry: %q", tc.label, text)
		}
		var fields []string
		for k := range out {
			fields = append(fields, k)
		}
		sort.Strings(fields)
		if got, want := strings.Join(fields, " "), "domain install_guide_url script_options_url site_id snippet"; got != want {
			t.Errorf("%s: the output's fields are %q, want %q: an added field breaks connected assistants", tc.label, got, want)
		}
	}
}

// ---------- quota and usage ----------

// * A tool is priced from its own arguments and charged to the key's meter —
// * the same meter REST uses — and every call leaves a usage row naming the
// * tool. A refused call is a rate_limited tool error with Retry-After data.
func TestMCPChargesPerToolAndRecordsUsage(t *testing.T) {
	env := newMCPEnv(t)
	s := env.session(t)
	env.store.stats = &database.Stats{Visitors: 50, Pageviews: 90}

	// ceil(30/7)=5 × (1+1 dim) × 1 × 5 filtered = 50 units.
	callTool(t, s, "get_stats", map[string]any{"site_id": testSiteA, "period": "30d", "filters": []string{"country==BE"}})
	// ceil(30/7)=5 × 1 × 3 = 15 units.
	callTool(t, s, "get_breakdown", map[string]any{"site_id": testSiteA, "dimension": "page", "period": "30d"})
	// free
	callTool(t, s, "search_docs", map[string]any{"query": "install"})

	month := time.Now().UTC().Format("2006-01")
	if got, _ := env.redis.Get("pulse:apiquota:key:" + liveKey().ID + ":" + month); got != "65" {
		t.Errorf("key meter = %q, want 65", got)
	}

	rows := env.usage.wait(t, 3)
	tools := map[string]*database.APIKeyUsage{}
	for _, r := range rows {
		if r.Endpoint != "/mcp" || r.Tool == nil {
			t.Fatalf("usage row %+v", r)
		}
		tools[*r.Tool] = r
	}
	if r := tools["get_stats"]; r == nil || r.CostUnits == nil || *r.CostUnits != 50 || r.SiteID == nil || *r.SiteID != testSiteA {
		t.Errorf("get_stats usage = %+v", r)
	}
	if r := tools["search_docs"]; r == nil || r.CostUnits != nil {
		t.Errorf("a free tool records no cost: %+v", r)
	}

	// * Over budget: refused as a tool error, never served.
	env.redis.Set("pulse:apiquota:org:"+testOrgA+":"+month, "10000")
	res, _ := callTool(t, s, "get_stats", map[string]any{"site_id": testSiteA})
	if !res.IsError || !strings.Contains(toolErrorText(res), `"type":"rate_limited"`) || !strings.Contains(toolErrorText(res), "retry_after_seconds") {
		t.Errorf("over budget: %s", toolErrorText(res))
	}
}

// * A call refused on its arguments alone costs nothing and touches no data:
// * an assistant that guesses wrong must not spend the customer's budget. The
// * refusal still leaves a usage row (forensics), with no cost and — for a
// * malformed id — no site, since api_key_usage.site_id is a UUID column.
func TestMCPMalformedCallsAreRefusedBeforeTheCharge(t *testing.T) {
	env := newMCPEnv(t)
	s := env.session(t)
	all := liveKey()
	all.ScopeAllSites, all.SiteIDs = true, nil
	env.keys.key = all // an all-sites key would otherwise send any string to Postgres

	cases := []struct {
		tool string
		args map[string]any
		code string
	}{
		{"get_stats", map[string]any{"site_id": "not-a-uuid"}, "invalid_site_id"},
		{"get_realtime", map[string]any{"site_id": "1; DROP TABLE sites"}, "invalid_site_id"},
		{"get_install_snippet", map[string]any{"site_id": ""}, "missing_site_id"},
		{"get_stats", map[string]any{"site_id": testSiteA, "period": "7d", "from": "2026-09-01", "to": "2026-09-07"}, "conflicting_range"},
		{"get_daily_series", map[string]any{"site_id": testSiteA, "from": "2026-09-07", "to": "2026-09-01"}, "invalid_date_range"},
		{"get_daily_series", map[string]any{"site_id": testSiteA, "from": "2024-01-01", "to": "2026-01-01"}, "invalid_date_range"},
		{"get_stats", map[string]any{"site_id": testSiteA, "filters": []string{"country=BE"}}, "invalid_filter"},
		{"get_stats", map[string]any{"site_id": testSiteA, "filters": []string{"country==BE", "browser==Firefox", "os==Linux"}}, "too_many_filter_dimensions"},
		{"get_breakdown", map[string]any{"site_id": testSiteA, "dimension": "page", "filters": []string{"nope==x"}}, "unknown_filter_dimension"},
		{"search_docs", map[string]any{"query": "   "}, "missing_query"},
	}
	for _, tc := range cases {
		res, _ := callTool(t, s, tc.tool, tc.args)
		if !res.IsError || !strings.Contains(toolErrorText(res), `"code":"`+tc.code+`"`) {
			t.Errorf("%s %v: want %s, got %s", tc.tool, tc.args, tc.code, toolErrorText(res))
		}
	}

	// * An enum the input schema declares is refused by the SDK itself, before
	// * the handler runs: free by construction, in the SDK's own words.
	res, _ := callTool(t, s, "get_breakdown", map[string]any{"site_id": testSiteA, "dimension": "city"})
	if !res.IsError || !strings.Contains(toolErrorText(res), "utm_campaign") {
		t.Errorf("an excluded dimension must be refused naming the accepted ones: %s", toolErrorText(res))
	}

	month := time.Now().UTC().Format("2006-01")
	for _, k := range []string{"pulse:apiquota:key:" + all.ID + ":" + month, "pulse:apiquota:org:" + testOrgA + ":" + month} {
		if env.redis.Exists(k) {
			got, _ := env.redis.Get(k)
			t.Errorf("a refused call was charged: %s = %s", k, got)
		}
	}
	if env.store.called != "" {
		t.Errorf("a refused call reached the store: %q", env.store.called)
	}
	for _, r := range env.usage.wait(t, len(cases)) {
		if r.CostUnits != nil || r.Status != http.StatusBadRequest {
			t.Errorf("refused call usage row = %+v", r)
		}
		if r.SiteID != nil && *r.SiteID != testSiteA {
			t.Errorf("a malformed site id reached the usage row: %q", *r.SiteID)
		}
	}
}

// ---------- the RBAC fuse ----------

// * Nothing on /mcp mounts RequirePermission today; the fuse makes sure a
// * grant principal that ever reaches it is refused like a key.
func TestMachineAuthModesAreFused(t *testing.T) {
	for _, mode := range []string{AuthModeAPIKey, AuthModeMCPGrant} {
		if !isMachineAuthMode(mode) {
			t.Errorf("%s is not fused", mode)
		}
	}
	if isMachineAuthMode("session") || isMachineAuthMode(nil) {
		t.Error("a session must not be treated as a machine principal")
	}
}

// * Mounting /mcp must create every counter cell at 0: deploy/mcp-rules.yml's
// * increase() rules and PulseMcpNotServed depend on it.
func TestMountMCPPreWarmsEveryMetricCell(t *testing.T) {
	env := newMCPEnv(t)
	if n := testutil.CollectAndCount(metrics.MCPToolCalls); n < len(mcpToolNames)*6*2 {
		t.Errorf("pulse_mcp_tool_calls_total has %d cells, want at least %d", n, len(mcpToolNames)*6*2)
	}
	// * The names the cells are warmed for are the registered tools, no more and no fewer. A tool missing from
	// * mcpToolNames is served all the same, with cells born at their first increment, which increase() cannot
	// * see. The count above cannot tell: it is taken from the same list.
	res, err := env.session(t).ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	listed := make([]string, 0, len(res.Tools))
	for _, tl := range res.Tools {
		listed = append(listed, tl.Name)
	}
	sort.Strings(listed)
	warmed := append([]string(nil), mcpToolNames...)
	sort.Strings(warmed)
	if strings.Join(listed, ",") != strings.Join(warmed, ",") {
		t.Errorf("the metric is warmed for %v and the registered tools are %v: the two lists must be the same", warmed, listed)
	}
	if n := testutil.CollectAndCount(metrics.MCPAuth); n < 9 {
		t.Errorf("pulse_mcp_auth_total has %d cells, want at least 9", n)
	}
	if v := testutil.ToFloat64(metrics.MCPToolCalls.WithLabelValues("get_realtime", "server_error", PrincipalMCPGrant)); v != 0 {
		t.Errorf("a warmed cell must start at 0, got %v", v)
	}
}

// * Tool schemas are a published contract (R6) and must be portable: a node
// * whose "type" is an array (jsonschema-go's spelling of a Go slice or
// * pointer) is rejected or silently weakened by clients that map tool schemas
// * onto a single-type dialect — the OpenAPI subset behind Gemini function
// * declarations, for one. Measured with MCP Inspector 2.8.0 --strict on
// * staging, 24-09-2026. Nullability survives as anyOf [T, null].
func TestMCPSchemasUseOneTypePerNode(t *testing.T) {
	env := newMCPEnv(t)
	res, err := env.session(t).ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var walk func(tool, path string, node any)
	walk = func(tool, path string, node any) {
		switch v := node.(type) {
		case map[string]any:
			if typ, ok := v["type"]; ok {
				if _, isList := typ.([]any); isList {
					t.Errorf("%s %s: type is a list %v", tool, path, typ)
				}
			}
			for k, child := range v {
				walk(tool, path+"."+k, child)
			}
		case []any:
			for i, child := range v {
				walk(tool, fmt.Sprintf("%s[%d]", path, i), child)
			}
		}
	}
	nullable := 0
	for _, tl := range res.Tools {
		for kind, sch := range map[string]any{"input": tl.InputSchema, "output": tl.OutputSchema} {
			raw, _ := json.Marshal(sch)
			var m any
			if err := json.Unmarshal(raw, &m); err != nil {
				t.Fatal(err)
			}
			walk(tl.Name, kind, m)
			nullable += strings.Count(string(raw), `{"type":"null"}`)
		}
	}
	// * The metrics must still be declared nullable (a null is "not measured", and
	// * clients cached schemas that allow it) — the fix spells nullability
	// * differently, it does not remove it.
	if nullable < 10 {
		t.Errorf("only %d nullable branches across all tools; the metrics lost their null", nullable)
	}
}

// * The imported-history fields (PULSE-103, M4 gate 5) in the portable spelling:
// * `imported` a REQUIRED object on the three tools that can include imported
// * history, its four strings anyOf [string, null] (nothing to say is null, never
// * ""), `included` a boolean; `instrument` a REQUIRED string on every day and
// * every breakdown row. A pointer `imported` would have been collapsed to a plain
// * object by mcpPortableSchema — a schema claiming "never null" — which is why it
// * is a value.
func TestMCPOutputSchemasDeclareImportedHistory(t *testing.T) {
	env := newMCPEnv(t)
	res, err := env.session(t).ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	type node struct {
		Type       string           `json:"type"`
		AnyOf      []node           `json:"anyOf"`
		Required   []string         `json:"required"`
		Properties map[string]*node `json:"properties"`
		Items      *node            `json:"items"`
	}
	schemaOf := func(tl *mcp.Tool) *node {
		raw, _ := json.Marshal(tl.OutputSchema)
		var n node
		if err := json.Unmarshal(raw, &n); err != nil {
			t.Fatal(err)
		}
		return &n
	}
	required := func(n *node, key string) bool {
		for _, r := range n.Required {
			if r == key {
				return true
			}
		}
		return false
	}
	checkImported := func(tool string, root *node) {
		// * OPTIONAL (M4-l): omitted when there is nothing to say, so a client holding the pre-M4
		// * tool list keeps validating a site without imported history.
		imp := root.Properties["imported"]
		if imp == nil || imp.Type != "object" || required(root, "imported") {
			t.Errorf("%s: imported must be an optional object, got %+v", tool, imp)
			return
		}
		if p := imp.Properties["included"]; p == nil || p.Type != "boolean" || !required(imp, "included") {
			t.Errorf("%s: imported.included must be a required boolean", tool)
		}
		for _, k := range []string{"from", "through", "source", "reason"} {
			p := imp.Properties[k]
			if p == nil || !required(imp, k) || p.Type != "" || len(p.AnyOf) != 2 || p.AnyOf[0].Type != "string" || p.AnyOf[1].Type != "null" {
				t.Errorf("%s: imported.%s must be a required anyOf [string, null], got %+v", tool, k, p)
			}
		}
	}
	checkInstrument := func(tool, list string, root *node) {
		l := root.Properties[list]
		if l == nil || l.Items == nil {
			t.Errorf("%s: no %s items", tool, list)
			return
		}
		if p := l.Items.Properties["instrument"]; p == nil || p.Type != "string" || required(l.Items, "instrument") {
			t.Errorf("%s: %s[].instrument must be an optional string (absent = measured), got %+v", tool, list, p)
		}
	}
	tools := map[string]*mcp.Tool{}
	for _, tl := range res.Tools {
		tools[tl.Name] = tl
	}
	checkImported("get_stats", schemaOf(tools["get_stats"]))
	daily := schemaOf(tools["get_daily_series"])
	checkImported("get_daily_series", daily)
	checkInstrument("get_daily_series", "days", daily)
	breakdown := schemaOf(tools["get_breakdown"])
	checkImported("get_breakdown", breakdown)
	checkInstrument("get_breakdown", "rows", breakdown)
	// * The prompt-injection marker is unchanged beside it: instrument did not take its place.
	if p := breakdown.Properties["rows"].Items.Properties["source"]; p == nil || p.Type != "string" {
		t.Errorf("get_breakdown rows[].source changed: %+v", p)
	}
	for _, name := range []string{"list_sites", "get_realtime", "get_install_snippet", "search_docs"} {
		if schemaOf(tools[name]).Properties["imported"] != nil {
			t.Errorf("%s declares imported: it never includes imported history", name)
		}
	}

	// * M4-l: every OUTPUT schema is open at every level, so a client that lists from now on accepts
	// * a later addition; every INPUT schema stays closed, because an unknown argument is a mistake.
	var closedAt func(path string, v any) []string
	closedAt = func(path string, v any) []string {
		var out []string
		switch n := v.(type) {
		case map[string]any:
			if ap, ok := n["additionalProperties"]; ok && ap != true {
				out = append(out, path)
			}
			for k, c := range n {
				out = append(out, closedAt(path+"/"+k, c)...)
			}
		case []any:
			for i, c := range n {
				out = append(out, closedAt(fmt.Sprintf("%s/%d", path, i), c)...)
			}
		}
		return out
	}
	for _, tl := range res.Tools {
		var out, in any
		rawOut, _ := json.Marshal(tl.OutputSchema)
		rawIn, _ := json.Marshal(tl.InputSchema)
		_ = json.Unmarshal(rawOut, &out)
		_ = json.Unmarshal(rawIn, &in)
		if closed := closedAt("", out); len(closed) > 0 {
			t.Errorf("%s: output schema is closed at %v; a later key would break every connected client", tl.Name, closed)
		}
		if len(closedAt("", in)) == 0 {
			t.Errorf("%s: input schema is no longer closed; unknown arguments must stay refused", tl.Name)
		}
	}
}

// * The D1 tool-description sentence (M4-i) is public copy. It shipped with analytics import and is
// * always present now: imported history stays readable while the data-import-disabled kill switch is
// * engaged (the switch stops new imports, never reads), so the sentence is true either way. Exactly
// * get_stats, get_daily_series and get_breakdown carry their one sentence, once, naming MCP's
// * top-level `imported`, and no other tool mentions imported history.
func TestMCPToolDescriptionsMentionImportedHistory(t *testing.T) {
	env := newMCPEnvWith(t, func(*MCPDeps) {})
	res, err := env.session(t).ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	notes := map[string]string{"get_stats": mcpImportedStatsNote, "get_daily_series": mcpImportedDailyNote, "get_breakdown": mcpImportedRowsNote}
	seen := 0
	for _, tl := range res.Tools {
		note, can := notes[tl.Name]
		switch {
		case can:
			seen++
			if strings.Count(tl.Description, note) != 1 || !strings.HasSuffix(tl.Description, note) {
				t.Errorf("%s = %q, want it to end with its imported-history sentence once: %q", tl.Name, tl.Description, note)
			}
		case strings.Contains(strings.ToLower(tl.Description), "import"):
			t.Errorf("%s mentions imported history: %q", tl.Name, tl.Description)
		}
	}
	if seen != len(notes) {
		t.Errorf("found %d of the %d tools that carry the sentence", seen, len(notes))
	}
	for name, note := range notes {
		if !strings.Contains(note, "imported says") || strings.Contains(note, "meta.imported") {
			t.Errorf("%s note must name MCP's top-level imported, not REST's meta.imported: %q", name, note)
		}
	}
}

// * The rule for visitors over a range (R0) is description text on the three tools that return
// * visitors over a range, and nowhere does a description still promise monthly deduplication.
// * Description text only: TestMCPOutputStaysValidForAClientThatListedBeforeM4 holds the schemas.
func TestMCPToolDescriptionsStateTheVisitorsRule(t *testing.T) {
	env := newMCPEnvWith(t, func(*MCPDeps) {})
	res, err := env.session(t).ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"get_stats":        mcpVisitorsNote,
		"get_breakdown":    mcpVisitorsNote,
		"get_daily_series": "Each day's visitors figure counts every visitor once for that day, so adding days up counts a returning reader once per day.",
	}
	seen := 0
	for _, tl := range res.Tools {
		if note, ok := want[tl.Name]; ok {
			seen++
			if strings.Count(tl.Description, note) != 1 {
				t.Errorf("%s: description carries the visitors rule %d times, want once: %q", tl.Name, strings.Count(tl.Description, note), tl.Description)
			}
		}
		if lower := strings.ToLower(tl.Description); strings.Contains(lower, "month") {
			t.Errorf("%s: a description still speaks of months: %q", tl.Name, tl.Description)
		}
	}
	if seen != len(want) {
		t.Errorf("found %d of the %d tools that return visitors over a range", seen, len(want))
	}
}
