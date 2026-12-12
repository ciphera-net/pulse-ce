package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// PULSE-173: the Audience → Languages card's grouped view.

func ensureLangGroupEventsPartitions(t *testing.T, db *database.Client) {
	t.Helper()
	for _, m := range []int{-2, -1, 0, 1} {
		if _, err := db.DB().Exec(`SELECT create_monthly_partition($1)`, m); err != nil {
			t.Fatalf("create events partition (months_ahead=%d): %v", m, err)
		}
	}
}

func insertLangGroupEvent(t *testing.T, db *database.Client, siteID, language string, ts time.Time) {
	t.Helper()
	id := uuid.New().String()
	_, err := db.DB().Exec(`
		INSERT INTO events (id, site_id, session_id, visitor_id, event_name, path, device_type, browser, timestamp, language, excluded)
		VALUES ($1, $2, $3, $3, 'pageview', '/', 'desktop', 'Edge', $4, $5, false)`,
		id, siteID, uuid.New().String(), ts, language)
	if err != nil {
		t.Fatalf("insert event: %v", err)
	}
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM events WHERE id = $1`, id) })
}

// TestGetLanguagesHandlerGroupParam pins the full-list handler's ?group=language switch: absent
// or any other value keeps today's per-locale "languages" response (an older frontend build that
// never sends the parameter sees no change); "language" returns the grouped shape under
// "language_groups", the SAME shape the bundled dashboard carries.
func TestGetLanguagesHandlerGroupParam(t *testing.T) {
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)
	ensureLangGroupEventsPartitions(t, db)

	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)
	base := time.Now().Add(-2 * time.Hour)
	insertLangGroupEvent(t, db, site.ID, "en-US", base)
	insertLangGroupEvent(t, db, site.ID, "en-GB", base.Add(time.Minute))
	insertLangGroupEvent(t, db, site.ID, "nl-NL", base.Add(2*time.Minute))

	router := gin.New()
	router.Use(setOrg(org))
	router.GET("/sites/:id/languages", GetLanguagesHandler(db))

	t.Run("no group param keeps the flat per-locale shape", func(t *testing.T) {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/sites/%s/languages", site.ID), nil))
		if w.Code != http.StatusOK {
			t.Fatalf("got %d, body %s", w.Code, w.Body.String())
		}
		var resp struct {
			Languages      []database.LanguageStat       `json:"languages"`
			LanguageGroups *[]database.LanguageGroupStat `json:"language_groups"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if len(resp.Languages) == 0 {
			t.Error("languages is empty — the flat view broke")
		}
		if resp.LanguageGroups != nil {
			t.Error("language_groups was present without ?group=language — the switch fired unconditionally")
		}
	})

	t.Run("group=language returns the grouped shape", func(t *testing.T) {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/sites/%s/languages?group=language", site.ID), nil))
		if w.Code != http.StatusOK {
			t.Fatalf("got %d, body %s", w.Code, w.Body.String())
		}
		if strings.Contains(w.Body.String(), `"languages"`) {
			t.Errorf("?group=language response still carries a \"languages\" key: %s", w.Body.String())
		}
		var resp struct {
			LanguageGroups []database.LanguageGroupStat `json:"language_groups"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		found := false
		for _, g := range resp.LanguageGroups {
			if g.Language == "en" {
				found = true
				if g.Visitors != 2 {
					t.Errorf("en group visitors = %d, want 2 (en-US + en-GB)", g.Visitors)
				}
			}
		}
		if !found {
			t.Errorf("no \"en\" group in the response: %s", w.Body.String())
		}
	})

	t.Run("an unrecognised group value is ignored", func(t *testing.T) {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/sites/%s/languages?group=bogus", site.ID), nil))
		if w.Code != http.StatusOK {
			t.Fatalf("got %d, body %s", w.Code, w.Body.String())
		}
		if !strings.Contains(w.Body.String(), `"languages"`) {
			t.Errorf("?group=bogus dropped the flat shape: %s", w.Body.String())
		}
	})
}

// TestBreakdownLanguageStaysPerLocale pins the published contract's unchanged half: the public
// read API's /breakdown route (RunBreakdown, publicv1_breakdown.go) still returns per-locale
// rows, never grouped ones. mockBreakdownStore's GetLanguageStats is the ONLY language method it
// implements — if RunBreakdown's language case were ever pointed at a grouped read instead, this
// would fail to compile or return nothing, not silently pass.
func TestBreakdownLanguageStaysPerLocale(t *testing.T) {
	store := &mockBreakdownStore{site: brusselsSite()}
	rec := callAuthed(t, breakdownRouter(store), breakdownPath("dimension=language"))
	if rec.Code != http.StatusOK {
		t.Fatalf("got %d, body %s", rec.Code, rec.Body.String())
	}
	env := decodeBreakdown(t, rec.Body.Bytes())
	if len(env.Data.Rows) != 1 || env.Data.Rows[0].Value != "de-DE" {
		t.Errorf("language breakdown rows = %+v, want exactly one per-locale row \"de-DE\" — "+
			"PULSE-173's grouping must not reach the public breakdown route", env.Data.Rows)
	}
}
