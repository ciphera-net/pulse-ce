package api

import (
	"context"
	"encoding/json"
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

// ---------------------------------------------------------------------------
// Per-user UI stamps (migration 180).
//
// What these pin, in order of how badly each would hurt if it broke:
//
//  1. A user with no row gets 200 and nulls, NEVER a 404. The client has three
//     states — done, not yet, not loaded — and a 404 on a fresh account reads
//     as "not loaded" forever, which silently retires the recovery prompt.
//  2. A write MERGES. Stamping one field must not clear another. This is the
//     only genuinely new logic in the change and the only way it can lose data.
//  3. The GDPR cascade removes the row. Nothing else would: pulse has no users
//     table, so a per-user table not named in the cascade survives an erasure.
//  4. The product tour's stamp is gone (the tour was removed on 04-12-2026): it is
//     never answered, and a tab that still sends it gets a 200 that changes nothing.
// ---------------------------------------------------------------------------

func mePrefsRouter(t *testing.T, db *database.Client, userID string) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	// Stand in for AuthMiddleware + RequireAuth: everything under /me reads the
	// user from the verified JWT context, never from the path or the body.
	auth := func(c *gin.Context) {
		if userID != "" {
			c.Set("userID", userID)
		}
	}
	r.GET("/me/preferences", auth, GetMyPreferencesHandler(db))
	r.PUT("/me/preferences", auth, UpdateMyPreferencesHandler(db))
	return r
}

func mePrefsUser(t *testing.T, db *database.Client) string {
	t.Helper()
	id := uuid.NewString()
	t.Cleanup(func() {
		_, _ = db.DeleteUserPreferencesByUserID(context.Background(), id)
	})
	return id
}

func doJSON(t *testing.T, r *gin.Engine, method, path, body string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w, out
}

func TestMePreferences_AbsentRowIsNullsNotFound(t *testing.T) {
	db := dbtesting.OpenDB(t)
	userID := mePrefsUser(t, db)
	r := mePrefsRouter(t, db, userID)

	w, body := doJSON(t, r, http.MethodGet, "/me/preferences", "")
	if w.Code != http.StatusOK {
		t.Fatalf("got %d, want 200 — a person with no stamps yet is not an error, "+
			"and a 404 here is indistinguishable from a broken endpoint", w.Code)
	}
	if v, ok := body["recovery_prompt_dismissed_at"]; !ok || v != nil {
		t.Errorf("recovery_prompt_dismissed_at = %v (present=%v), want an explicit null", v, ok)
	}
}

func TestMePreferences_WriteMergesAndNeverClearsAnother(t *testing.T) {
	db := dbtesting.OpenDB(t)
	userID := mePrefsUser(t, db)
	r := mePrefsRouter(t, db, userID)

	dismissedAt := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
	if w, _ := doJSON(t, r, http.MethodPut, "/me/preferences",
		`{"recovery_prompt_dismissed_at":"`+dismissedAt+`"}`); w.Code != http.StatusOK {
		t.Fatalf("first write: got %d, want 200", w.Code)
	}

	// A second write naming ONLY another field. If the merge is wrong this
	// clears the stamp and the person is shown the prompt again forever.
	w, body := doJSON(t, r, http.MethodPut, "/me/preferences", `{"theme":"light"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("second write: got %d, want 200", w.Code)
	}
	if body["recovery_prompt_dismissed_at"] == nil {
		t.Error("writing theme CLEARED recovery_prompt_dismissed_at — the merge is a " +
			"replace, so every write destroys the stamps and the prompt returns")
	}
	if body["theme"] != "light" {
		t.Errorf("theme = %v, want light", body["theme"])
	}

	// And the answer is the stored truth, not an echo of the request.
	_, after := doJSON(t, r, http.MethodGet, "/me/preferences", "")
	if after["recovery_prompt_dismissed_at"] == nil || after["theme"] != "light" {
		t.Errorf("re-read lost a field: %v", after)
	}
}

func TestMePreferences_EmptyBodyChangesNothing(t *testing.T) {
	db := dbtesting.OpenDB(t)
	userID := mePrefsUser(t, db)
	r := mePrefsRouter(t, db, userID)

	dismissedAt := time.Now().UTC().Format(time.RFC3339)
	if w, _ := doJSON(t, r, http.MethodPut, "/me/preferences",
		`{"recovery_prompt_dismissed_at":"`+dismissedAt+`"}`); w.Code != http.StatusOK {
		t.Fatalf("seed write: got %d", w.Code)
	}
	// An explicit null must be as inert as an omission — both mean "leave it".
	w, body := doJSON(t, r, http.MethodPut, "/me/preferences", `{"recovery_prompt_dismissed_at":null}`)
	if w.Code != http.StatusOK {
		t.Fatalf("got %d, want 200", w.Code)
	}
	if body["recovery_prompt_dismissed_at"] == nil {
		t.Error("an explicit null cleared the stamp — nothing in the product un-dismisses the prompt, " +
			"and a write that can silently clear one is how it would happen by accident")
	}
}

// A tab loaded before the tour's removal may still send its stamp until it
// reloads. That write must not fail (the dashboard would log an error for a
// stamp nobody reads any more) and must change nothing, and no answer carries
// the field again.
func TestMePreferences_TheRemovedTourStampIsIgnored(t *testing.T) {
	db := dbtesting.OpenDB(t)
	userID := mePrefsUser(t, db)
	r := mePrefsRouter(t, db, userID)

	if w, _ := doJSON(t, r, http.MethodPut, "/me/preferences", `{"theme":"light"}`); w.Code != http.StatusOK {
		t.Fatalf("seed write: got %d", w.Code)
	}
	w, body := doJSON(t, r, http.MethodPut, "/me/preferences",
		`{"tour_completed_at":"`+time.Now().UTC().Format(time.RFC3339)+`"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("an old tab's tour stamp: got %d, want 200", w.Code)
	}
	if _, ok := body["tour_completed_at"]; ok {
		t.Error("the PUT answer still carries tour_completed_at")
	}
	if body["theme"] != "light" || body["recovery_prompt_dismissed_at"] != nil {
		t.Errorf("an ignored field changed the row: %v", body)
	}
	_, after := doJSON(t, r, http.MethodGet, "/me/preferences", "")
	if _, ok := after["tour_completed_at"]; ok {
		t.Error("the GET answer still carries tour_completed_at")
	}
}

func TestMePreferences_RefusesWithoutAUser(t *testing.T) {
	db := dbtesting.OpenDB(t)
	r := mePrefsRouter(t, db, "") // no userID set on the context

	if w, _ := doJSON(t, r, http.MethodGet, "/me/preferences", ""); w.Code != http.StatusUnauthorized {
		t.Errorf("GET without a user: got %d, want 401", w.Code)
	}
	if w, _ := doJSON(t, r, http.MethodPut, "/me/preferences", `{}`); w.Code != http.StatusUnauthorized {
		t.Errorf("PUT without a user: got %d, want 401", w.Code)
	}
}

func TestMePreferences_ErasureRemovesTheRow(t *testing.T) {
	db := dbtesting.OpenDB(t)
	userID := mePrefsUser(t, db)
	ctx := context.Background()

	if _, err := db.UpsertUserPreferences(ctx, userID, database.UserPreferences{
		RecoveryPromptDismissedAt: ptrTime(time.Now().UTC()),
	}); err != nil {
		t.Fatalf("seed: %v", err)
	}

	n, err := db.DeleteUserPreferencesByUserID(ctx, userID)
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if n != 1 {
		t.Fatalf("deleted %d rows, want 1 — a per-user table absent from the erasure cascade "+
			"outlives the account forever, because pulse has no users table to cascade from", n)
	}
	prefs, err := db.GetUserPreferences(ctx, userID)
	if err != nil {
		t.Fatalf("re-read: %v", err)
	}
	if prefs.RecoveryPromptDismissedAt != nil {
		t.Error("the stamp survived erasure")
	}
}

func ptrTime(t time.Time) *time.Time { return &t }

// ── time_display (migration 188) ─────────────────────────────────────────────

func TestMePreferences_TimeDisplayDefaultsToSiteWithoutARow(t *testing.T) {
	db := dbtesting.OpenDB(t)
	userID := mePrefsUser(t, db)
	r := mePrefsRouter(t, db, userID)

	_, body := doJSON(t, r, http.MethodGet, "/me/preferences", "")
	if body["time_display"] != "site" {
		t.Errorf("time_display for a fresh account = %v, want \"site\" — the default is a real answer "+
			"(instants in the website's own timezone), not an unknown, so a missing row must report it", body["time_display"])
	}
}

func TestMePreferences_TimeDisplayRejectsAnUnknownMode(t *testing.T) {
	db := dbtesting.OpenDB(t)
	userID := mePrefsUser(t, db)
	r := mePrefsRouter(t, db, userID)

	w, body := doJSON(t, r, http.MethodPut, "/me/preferences", `{"time_display":"Europe/Brussels"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("got %d, want 400 — a zone name is not a mode; the column would reject it as a "+
			"constraint violation and surface as a 500 with no field named", w.Code)
	}
	if msg, _ := body["error"].(string); !strings.Contains(msg, "time_display") {
		t.Errorf("error %q does not name the field", msg)
	}
}

func TestMePreferences_TimeDisplayRoundTripsAndSurvivesOtherWrites(t *testing.T) {
	db := dbtesting.OpenDB(t)
	userID := mePrefsUser(t, db)
	r := mePrefsRouter(t, db, userID)

	w, body := doJSON(t, r, http.MethodPut, "/me/preferences", `{"time_display":"utc"}`)
	if w.Code != http.StatusOK || body["time_display"] != "utc" {
		t.Fatalf("write utc: got %d %v", w.Code, body["time_display"])
	}

	// A write naming only a stamp must not reset the mode. This is the case the
	// INSERT's COALESCE($4,'site') could silently break if the UPDATE arm read
	// EXCLUDED.time_display instead of the raw parameter.
	dismissedAt := time.Now().UTC().Format(time.RFC3339)
	w, body = doJSON(t, r, http.MethodPut, "/me/preferences", `{"recovery_prompt_dismissed_at":"`+dismissedAt+`"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("stamp write: got %d", w.Code)
	}
	if body["time_display"] != "utc" {
		t.Errorf("a stamp-only write changed time_display to %v — the merge clobbered a field it was never asked to touch", body["time_display"])
	}
	if body["recovery_prompt_dismissed_at"] == nil {
		t.Error("the stamp itself was not stored")
	}

	// And an explicit null is as inert as an omission, like the stamps.
	_, body = doJSON(t, r, http.MethodPut, "/me/preferences", `{"time_display":null}`)
	if body["time_display"] != "utc" {
		t.Errorf("an explicit null changed time_display to %v", body["time_display"])
	}

	_, after := doJSON(t, r, http.MethodGet, "/me/preferences", "")
	if after["time_display"] != "utc" {
		t.Errorf("re-read time_display = %v, want utc", after["time_display"])
	}
}

// ── theme (migration 190) ────────────────────────────────────────────────────

func TestMePreferences_ThemeDefaultsToDarkWithoutARow(t *testing.T) {
	db := dbtesting.OpenDB(t)
	userID := mePrefsUser(t, db)
	r := mePrefsRouter(t, db, userID)

	_, body := doJSON(t, r, http.MethodGet, "/me/preferences", "")
	if body["theme"] != "dark" {
		t.Errorf("theme for a fresh account = %v, want \"dark\" — dark is the default for everyone "+
			"(design D2), and a missing row must report it rather than leave the client to guess", body["theme"])
	}
}

func TestMePreferences_ThemeRejectsAnUnknownValue(t *testing.T) {
	db := dbtesting.OpenDB(t)
	userID := mePrefsUser(t, db)
	r := mePrefsRouter(t, db, userID)

	// "auto" is what a client might send meaning 'system'; the set is closed.
	w, body := doJSON(t, r, http.MethodPut, "/me/preferences", `{"theme":"auto"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("got %d, want 400 — the CHECK constraint would otherwise surface as a 500 with no field named", w.Code)
	}
	if msg, _ := body["error"].(string); !strings.Contains(msg, "theme") {
		t.Errorf("error %q does not name the field", msg)
	}
}

func TestMePreferences_ThemeRoundTripsAllThreeValues(t *testing.T) {
	db := dbtesting.OpenDB(t)
	userID := mePrefsUser(t, db)
	r := mePrefsRouter(t, db, userID)

	for _, v := range []string{"light", "system", "dark"} {
		w, body := doJSON(t, r, http.MethodPut, "/me/preferences", `{"theme":"`+v+`"}`)
		if w.Code != http.StatusOK || body["theme"] != v {
			t.Fatalf("write %s: got %d %v", v, w.Code, body["theme"])
		}
		_, after := doJSON(t, r, http.MethodGet, "/me/preferences", "")
		if after["theme"] != v {
			t.Errorf("re-read after writing %s = %v", v, after["theme"])
		}
	}
}

// The two display fields share one row and one statement. Each must survive a
// write that names only the other: this is the case the INSERT's COALESCE
// fallbacks ('site', 'dark') would silently break if an UPDATE arm read
// EXCLUDED.<column> instead of the raw parameter.
func TestMePreferences_ThemeAndTimeDisplayDoNotClobberEachOther(t *testing.T) {
	db := dbtesting.OpenDB(t)
	userID := mePrefsUser(t, db)
	r := mePrefsRouter(t, db, userID)

	if w, _ := doJSON(t, r, http.MethodPut, "/me/preferences", `{"theme":"light"}`); w.Code != http.StatusOK {
		t.Fatalf("write theme: got %d", w.Code)
	}
	_, body := doJSON(t, r, http.MethodPut, "/me/preferences", `{"time_display":"utc"}`)
	if body["theme"] != "light" {
		t.Errorf("a time_display-only write changed theme to %v", body["theme"])
	}
	_, body = doJSON(t, r, http.MethodPut, "/me/preferences", `{"theme":"system"}`)
	if body["time_display"] != "utc" {
		t.Errorf("a theme-only write changed time_display to %v", body["time_display"])
	}
	dismissedAt := time.Now().UTC().Format(time.RFC3339)
	_, body = doJSON(t, r, http.MethodPut, "/me/preferences", `{"recovery_prompt_dismissed_at":"`+dismissedAt+`","theme":null}`)
	if body["theme"] != "system" || body["time_display"] != "utc" {
		t.Errorf("a stamp write with theme:null changed the display fields to theme=%v time_display=%v",
			body["theme"], body["time_display"])
	}
}
