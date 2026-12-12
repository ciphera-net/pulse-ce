//go:build !community

package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func ingestDropsRouter(db *database.Client, cfg *config.Config) *gin.Engine {
	r := gin.New()
	g := r.Group("/internal")
	g.Use(InternalAuthMiddleware(cfg))
	ga := g.Group("/admin")
	ga.GET("/sites/:id/ingest-drops", AdminSiteIngestDropsHandler(db))
	return r
}

func TestAdminIngestDrops_RequiresInternalSecret(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{InternalSecretWarden: testInternalSecret}
	r := ingestDropsRouter(database.NewTestClient(), cfg)

	req := httptest.NewRequest(http.MethodGet, "/internal/admin/sites/"+uuid.New().String()+"/ingest-drops", nil)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusUnauthorized {
		t.Fatalf("the drop taxonomy must not be readable without the internal secret, got %d", w.Code)
	}
}

// * `days` is validated BEFORE the site is loaded, so a bad window is refused
// * without a database round trip and — more importantly — is refused rather
// * than clamped. A clamp answers a different question than the one asked while
// * labelling the answer as the one asked.
func TestAdminIngestDrops_RejectsOutOfRangeDays(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{InternalSecretWarden: testInternalSecret}
	r := ingestDropsRouter(database.NewTestClient(), cfg)

	for _, days := range []string{"0", "-1", "91", "365", "abc"} {
		req := httptest.NewRequest(http.MethodGet,
			"/internal/admin/sites/"+uuid.New().String()+"/ingest-drops?days="+days, nil)
		req.Header.Set("X-Internal-Secret", testInternalSecret)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)

		if w.Code != http.StatusBadRequest {
			t.Errorf("days=%s: want 400 (refused, not clamped), got %d", days, w.Code)
		}
	}
}

func TestAdminIngestDrops_RejectsNonUUIDSite(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{InternalSecretWarden: testInternalSecret}
	r := ingestDropsRouter(database.NewTestClient(), cfg)

	req := httptest.NewRequest(http.MethodGet, "/internal/admin/sites/not-a-uuid/ingest-drops", nil)
	req.Header.Set("X-Internal-Secret", testInternalSecret)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusBadRequest {
		t.Errorf("a slug or arbitrary string must not reach the query; want 400, got %d", w.Code)
	}
}

// 🔴 THE OPERATOR-ONLY BOUNDARY, ENFORCED AS DATA RATHER THAN AS A COMMENT.
//
// The `reason` slugs this handler returns are the internal ingest-drop taxonomy;
// `quarantined` names a Cerberus outcome. Publishing them to a site owner is
// exactly the disclosure the per-site quarantine STATS endpoint was found
// leaking on 28-08-2026 while its sibling EVENTS endpoint correctly redacted the
// same fields — the boundary held on one route and was bypassed one route over.
//
// This reads main.go and asserts AdminSiteIngestDropsHandler is registered on
// exactly one line, and that the line is inside the /internal/admin group. A
// comment saying "operator-only" cannot fail; this can.
func TestAdminIngestDrops_IsMountedOnlyOnTheInternalAdminSurface(t *testing.T) {
	src, err := readServerWiring()
	if err != nil {
		t.Fatalf("read main.go: %v", err)
	}

	var mounts []string
	for _, line := range strings.Split(string(src), "\n") {
		if strings.Contains(line, "AdminSiteIngestDropsHandler") {
			mounts = append(mounts, strings.TrimSpace(line))
		}
	}

	if len(mounts) != 1 {
		t.Fatalf("AdminSiteIngestDropsHandler must be mounted exactly once, found %d: %v", len(mounts), mounts)
	}
	// The registrar must be the internal admin group, not any other router group.
	if !regexp.MustCompile(`^internalAdmin\.GET\(`).MatchString(mounts[0]) {
		t.Errorf("the drop taxonomy is mounted outside internalAdmin — this publishes internal detection slugs to whoever can reach that group:\n  %s", mounts[0])
	}
}

// * Companion to the above: the reason constants the handler can return must all
// * be ones the migration's CHECK allows. A reason added in Go but not in the
// * migration would abort a whole flush transaction, taking every other site's
// * counts with it.
func TestIngestDropReasons_MatchTheMigrationCheck(t *testing.T) {
	// * The CHECK's newest definition: migration 278 replaced 166's to add the bot filter's
	// * request-rule reasons. A later migration that replaces it again moves this line with it.
	migration, err := os.ReadFile(filepath.Join("..", "..", "migrations", "278_site_ingest_drops_bot_reasons.sql"))
	if err != nil {
		t.Fatalf("read migration: %v", err)
	}
	recorder, err := os.ReadFile(filepath.Join("..", "..", "internal", "ingestdrops", "recorder.go"))
	if err != nil {
		t.Fatalf("read recorder: %v", err)
	}

	inGo := map[string]bool{}
	for _, m := range regexp.MustCompile(`Reason\w+\s+Reason\s+=\s+"([a-z_]+)"`).FindAllStringSubmatch(string(recorder), -1) {
		inGo[m[1]] = true
	}
	if len(inGo) == 0 {
		t.Fatal("found no Reason constants — the extraction regex has drifted from the source")
	}

	check := regexp.MustCompile(`(?s)CHECK \(reason IN \((.*?)\)\)`).FindStringSubmatch(string(migration))
	if check == nil {
		t.Fatal("could not find the reason CHECK in migration 278")
	}
	inSQL := map[string]bool{}
	for _, m := range regexp.MustCompile(`'([a-z_]+)'`).FindAllStringSubmatch(check[1], -1) {
		inSQL[m[1]] = true
	}

	for r := range inGo {
		if !inSQL[r] {
			t.Errorf("reason %q exists in Go but not in the migration CHECK — recording it would abort the whole flush transaction", r)
		}
	}
	for r := range inSQL {
		if !inGo[r] {
			t.Errorf("reason %q is allowed by the migration but no Go constant produces it — dead taxonomy", r)
		}
	}
}

// TestIngestDropReasons_MatchTheMetricWarmingList is the THIRD corner of the
// same triangle, and it was missing until 14-09-2026.
//
// The test above pins the Go vocabulary against the migration's CHECK, so a
// reason cannot be recorded that the database will refuse. Nothing pinned it
// against metrics.IngestDropReasons — the list that decides which cells of
// pulse_ingest_dropped_total exist at process start — and the two had drifted:
// `site_rate_limit` and `session_rate_limit` were recorded per-site in Postgres
// all along while having no Prometheus cell at all, so any rule written against
// either would have been permanently silent, and once the first one fired its
// first observed sample would already have been non-zero, leaving increase()
// with no rise to see. Found while building the customer-facing ingest-health
// surface, which publishes `site_rate_limit` as one of its three causes.
//
// Both directions matter. A reason with no cell is an invisible drop path; a
// cell with no reason is a series that can never move, which reads as health.
func TestIngestDropReasons_MatchTheMetricWarmingList(t *testing.T) {
	recorder, err := os.ReadFile(filepath.Join("..", "..", "internal", "ingestdrops", "recorder.go"))
	if err != nil {
		t.Fatalf("read recorder: %v", err)
	}
	inGo := map[string]bool{}
	for _, m := range regexp.MustCompile(`Reason\w+\s+Reason\s+=\s+"([a-z_]+)"`).FindAllStringSubmatch(string(recorder), -1) {
		inGo[m[1]] = true
	}
	if len(inGo) == 0 {
		t.Fatal("found no Reason constants — the extraction regex has drifted from the source")
	}

	warmed := map[string]bool{}
	for _, r := range metrics.IngestDropReasons {
		warmed[r] = true
	}
	for r := range inGo {
		if !warmed[r] {
			t.Errorf("reason %q is recorded but has no warmed Prometheus cell — a rule against pulse_ingest_dropped_total{reason=%q} would be permanently silent", r, r)
		}
	}
	for r := range warmed {
		if !inGo[r] {
			t.Errorf("metrics.IngestDropReasons warms %q but no Go constant records it — a series that can never move reads as health", r)
		}
	}
}

// 🔴 THE WIRE SHAPE, ASSERTED ON THE RAW BYTES.
//
// With nothing in range the endpoint used to answer `"buckets": null` — a Go nil
// slice marshalling straight through — and a consumer doing `buckets.map(...)`
// throws on it. Found in production on 28-08-2026, the day the endpoint shipped.
//
// ⚠️ This asserts the JSON TEXT rather than an unmarshalled value, and that is
// the point: `json.Unmarshal` turns both `null` and `[]` into a nil map entry or
// an empty slice depending on the target type, so a decoded assertion passes
// against the bug. The bytes are what the browser gets.
//
// The data layer has its own test for the same property; this one is what
// catches a regression introduced BETWEEN the two — a handler that re-wraps, a
// DTO that copies into a fresh nil slice, a `omitempty` added to the field.
func TestAdminIngestDrops_EmptyRangeIsAnEmptyArrayNotNull(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := dbtesting.OpenDB(t)
	ctx := context.Background()

	siteID := uuid.NewString()
	slug := "d5w-" + siteID[:8]
	if _, err := db.GetDB().ExecContext(ctx, `
		INSERT INTO sites (id, user_id, domain, name, timezone, slug)
		VALUES ($1, $2, $3, $4, $5, $6)`,
		siteID, uuid.NewString(), slug+".example", "D5 wire test", "Europe/Brussels", slug); err != nil {
		t.Fatalf("seed site: %v", err)
	}
	t.Cleanup(func() {
		_, _ = db.GetDB().ExecContext(context.Background(), `DELETE FROM sites WHERE id = $1`, siteID)
	})

	cfg := &config.Config{InternalSecretWarden: testInternalSecret}
	r := ingestDropsRouter(db, cfg)
	req := httptest.NewRequest(http.MethodGet, "/internal/admin/sites/"+siteID+"/ingest-drops", nil)
	req.Header.Set("X-Internal-Secret", testInternalSecret)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if strings.Contains(body, `"buckets":null`) {
		t.Fatalf("`buckets` came back as null. A consumer calling .map() on it throws, and "+
			"an empty range is this panel's most ordinary case, not an edge one.\n  %s", body)
	}
	if !strings.Contains(body, `"buckets":[]`) {
		t.Fatalf("expected `\"buckets\":[]` in the response body, got:\n  %s", body)
	}
	// `total: 0` beside `buckets: []` is what makes the answer unambiguous —
	// "we looked and there were none", rather than "no answer".
	if !strings.Contains(body, `"total":0`) {
		t.Errorf("expected `\"total\":0` beside the empty array, got:\n  %s", body)
	}
}
