package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// The page's filters reach the two event-property reads (15-11-2026).
//
// The dashboard lists an event with a count that follows the page's filters (the goals card reads
// the event rows that match them). Opening the event reads its property keys and values from
// GET /sites/:id/goals/:eventName/properties[/:propName], and until this change neither read took
// a filter: the handlers never parsed `filters` and the statements had no place for one. Measured
// on the demo site with "device is mobile" on: the card read 1,217 for one event and that event's
// property values, opened under it, added up to 2,019, the whole site's.
//
// The rule these tests pin: under any filter list, a property that every event of a name carries
// adds up to that event's count on the goals card. Both reads apply the same filters to the same
// rows. An event_name filter is the one exception: the path names the event, so it is dropped.
//
// MUTATION CHECKS (each run on 15-11-2026 against a local Postgres, then restored):
//   - the Postgres values leaf building its clause over no filters (BuildFilterClause(nil, 7)):
//     six of the nine subtests fail. "device is mobile" reads pro=2, free=2, team=1 where the
//     card says 3. The keys leaf, mutated the same way: the same six.
//   - eventPropertyFilters returning the parsed list without StripEventNameFilter: the
//     event_name subtest fails (the read answers nothing for signup).
//   - eventPropertyFilters reading no filters at all (returning nil, true): seven subtests fail,
//     and "a malformed filter" answers 200.
//
// What this test CANNOT see: it runs on the Postgres leaf (no ClickHouse engine is configured
// here), and production answers from the ClickHouse arm. A handler that handed its filters to the
// leaf and built its arm over none passes all nine subtests (measured). That line is pinned by
// TestEventPropertyRoutesApplyThePageFiltersOnClickHouse, on rows only ClickHouse holds.

func TestEventPropertyReadsFollowThePageFilters(t *testing.T) {
	db := dbtesting.OpenDB(t)
	gin.SetMode(gin.TestMode)

	org := dbtesting.SeedOrg(t, db)
	site := dbtesting.SeedSite(t, db, org)

	insert := func(eventName, path, device, props string) {
		t.Helper()
		_, err := db.DB().Exec(`
			INSERT INTO events (id, site_id, session_id, event_name, path, device_type, properties, timestamp)
			VALUES ($1, $2, $3, $4, $5, $6, $7::jsonb, $8)`,
			uuid.New().String(), site.ID, strings.ReplaceAll(uuid.New().String(), "-", ""), eventName, path, device, props,
			time.Now().Add(-3*time.Minute))
		if err != nil {
			t.Fatalf("insert %s event: %v", eventName, err)
		}
	}
	t.Cleanup(func() { _, _ = db.DB().Exec(`DELETE FROM events WHERE site_id = $1`, site.ID) })

	// Five signups, every one carrying `plan`: three on a phone on /pricing, two on a desktop on /.
	// One purchase on a phone, so an event_name filter has another event to name.
	insert("signup", "/pricing", "mobile", `{"plan":"pro"}`)
	insert("signup", "/pricing", "mobile", `{"plan":"pro"}`)
	insert("signup", "/pricing", "mobile", `{"plan":"team"}`)
	insert("signup", "/", "desktop", `{"plan":"free"}`)
	insert("signup", "/", "desktop", `{"plan":"free"}`)
	insert("purchase", "/checkout", "mobile", `{"plan":"pro"}`)

	router := gin.New()
	router.Use(setOrg(org))
	router.GET("/sites/:id/goals/stats", GetGoalStatsHandler(db))
	router.GET("/sites/:id/goals/:eventName/properties", GetEventPropertyKeysHandler(db))
	router.GET("/sites/:id/goals/:eventName/properties/:propName", GetEventPropertyValuesHandler(db))

	get := func(path, filters string) *httptest.ResponseRecorder {
		t.Helper()
		q := "?minutes=30&limit=100"
		if filters != "" {
			q += "&filters=" + url.QueryEscape(filters)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/sites/%s%s%s", site.ID, path, q), nil))
		return w
	}
	// The card's count for one event under the filters, 0 when the card does not list it.
	cardCount := func(event, filters string) int {
		t.Helper()
		w := get("/goals/stats", filters)
		if w.Code != http.StatusOK {
			t.Fatalf("goals/stats [%s]: %d %s", filters, w.Code, w.Body.String())
		}
		var body struct {
			GoalCounts []struct {
				EventName string `json:"event_name"`
				Count     int    `json:"count"`
			} `json:"goal_counts"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("goals/stats [%s]: %v", filters, err)
		}
		for _, g := range body.GoalCounts {
			if g.EventName == event {
				return g.Count
			}
		}
		return 0
	}
	keys := func(event, filters string) map[string]int {
		t.Helper()
		w := get("/goals/"+event+"/properties", filters)
		if w.Code != http.StatusOK {
			t.Fatalf("keys of %s [%s]: %d %s", event, filters, w.Code, w.Body.String())
		}
		var body struct {
			Keys []struct {
				Key   string `json:"key"`
				Count int    `json:"count"`
			} `json:"keys"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("keys of %s [%s]: %v", event, filters, err)
		}
		out := map[string]int{}
		for _, k := range body.Keys {
			out[k.Key] = k.Count
		}
		return out
	}
	values := func(event, prop, filters string) map[string]int {
		t.Helper()
		w := get("/goals/"+event+"/properties/"+prop, filters)
		if w.Code != http.StatusOK {
			t.Fatalf("values of %s.%s [%s]: %d %s", event, prop, filters, w.Code, w.Body.String())
		}
		var body struct {
			Values []struct {
				Value string `json:"value"`
				Count int    `json:"count"`
			} `json:"values"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("values of %s.%s [%s]: %v", event, prop, filters, err)
		}
		out := map[string]int{}
		for _, v := range body.Values {
			out[v.Value] = v.Count
		}
		return out
	}
	sum := func(m map[string]int) (n int) {
		for _, c := range m {
			n += c
		}
		return n
	}
	same := func(got, want map[string]int) bool {
		if len(got) != len(want) {
			return false
		}
		for k, v := range want {
			if got[k] != v {
				return false
			}
		}
		return true
	}

	for _, tc := range []struct {
		name    string
		filters string
		card    int            // signup's count on the goals card under these filters
		plan    map[string]int // signup's `plan` values under the same filters
	}{
		{"no filter", "", 5, map[string]int{"pro": 2, "free": 2, "team": 1}},
		{"device is mobile", "v2:device|is|mobile", 3, map[string]int{"pro": 2, "team": 1}},
		{"device is not mobile", "v2:device|is_not|mobile", 2, map[string]int{"free": 2}},
		{"page contains", "v2:page|contains|pric", 3, map[string]int{"pro": 2, "team": 1}},
		{"two filters are both applied", "v2:device|is|mobile,page|is|/pricing", 3, map[string]int{"pro": 2, "team": 1}},
		{"two values in one filter are either", "v2:device|is|mobile;desktop", 5, map[string]int{"pro": 2, "free": 2, "team": 1}},
		{"a filter nothing matches", "v2:device|is|tablet", 0, map[string]int{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := cardCount("signup", tc.filters); got != tc.card {
				t.Fatalf("the goals card reads %d for signup, want %d: the fixture is not what the case assumes", got, tc.card)
			}
			got := values("signup", "plan", tc.filters)
			if !same(got, tc.plan) {
				t.Errorf("plan values = %v, want %v", got, tc.plan)
			}
			// The rule itself: the values add up to the card's count, whatever the filter.
			if sum(got) != tc.card {
				t.Errorf("plan values add up to %d, the goals card reads %d under the same filters", sum(got), tc.card)
			}
			k := keys("signup", tc.filters)
			if tc.card == 0 {
				if len(k) != 0 {
					t.Errorf("keys = %v, want none", k)
				}
			} else if !same(k, map[string]int{"plan": tc.card}) {
				t.Errorf("keys = %v, want plan=%d", k, tc.card)
			}
		})
	}

	// The path names the event. The page may be filtered to another event (the card then lists that
	// one alone); a read for signup still answers for signup, under the page's other filters.
	t.Run("an event_name filter of the page is not applied to the path's event", func(t *testing.T) {
		const filters = "v2:event_name|is|purchase,device|is|mobile"
		if got := cardCount("purchase", filters); got != 1 {
			t.Fatalf("the goals card reads %d for purchase, want 1", got)
		}
		if got, want := values("signup", "plan", filters), (map[string]int{"pro": 2, "team": 1}); !same(got, want) {
			t.Errorf("plan values = %v, want %v (signup on a phone)", got, want)
		}
		if got, want := keys("signup", filters), (map[string]int{"plan": 3}); !same(got, want) {
			t.Errorf("keys = %v, want %v", got, want)
		}
	})

	// ParseFilters' own refusal reaches both routes now that they parse: a filter that cannot be
	// read is a 400, never an unfiltered answer.
	t.Run("a malformed filter is refused", func(t *testing.T) {
		for _, path := range []string{"/goals/signup/properties", "/goals/signup/properties/plan"} {
			if w := get(path, "v2:device|was|mobile"); w.Code != http.StatusBadRequest {
				t.Errorf("%s with an unknown operator: %d, want 400 (%s)", path, w.Code, w.Body.String())
			}
			if w := get(path, "v2:nonsense|is|x"); w.Code != http.StatusBadRequest {
				t.Errorf("%s with an unknown dimension: %d, want 400 (%s)", path, w.Code, w.Body.String())
			}
		}
	})
}

// eventPropertyFilters is the one place both handlers read their filters: the event_name filter
// goes, every other filter stays in the order it came.
func TestEventPropertyFiltersDropTheEventNameFilterAndKeepTheRest(t *testing.T) {
	gin.SetMode(gin.TestMode)
	parse := func(raw string) ([]database.DimensionFilter, bool, int) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		target := "/x"
		if raw != "" {
			target += "?filters=" + url.QueryEscape(raw)
		}
		c.Request = httptest.NewRequest(http.MethodGet, target, nil)
		// A member's read: ParseFilters refuses every filter on a public-scoped one, and a
		// context that recorded no membership counts as public-scoped.
		markSiteMember(c, true)
		pf, ok := eventPropertyFilters(c)
		return pf.Dimensions, ok, w.Code
	}

	filters, ok, _ := parse("v2:event_name|is|purchase,device|is|mobile,event_name|is_not|signup,page|contains|pric")
	if !ok {
		t.Fatal("a well-formed filter list was refused")
	}
	got := make([]string, len(filters))
	for i, f := range filters {
		got[i] = f.Dimension + "|" + f.Operator + "|" + strings.Join(f.Values, ";")
	}
	if want := "device|is|mobile,page|contains|pric"; strings.Join(got, ",") != want {
		t.Errorf("filters = %q, want %q", strings.Join(got, ","), want)
	}

	if filters, ok, _ := parse(""); !ok || len(filters) != 0 {
		t.Errorf("no filters parameter: (%v, %v), want (none, true)", filters, ok)
	}
	if _, ok, code := parse("v2:device|was|mobile"); ok || code != http.StatusBadRequest {
		t.Errorf("an unknown operator: ok=%v code=%d, want a 400 already written", ok, code)
	}
}

type fixedImportScope struct{ err error }

func (f fixedImportScope) LoadImportScope(context.Context, *database.Site) (*database.ImportScope, error) {
	return nil, f.err
}

// A filter list ClickHouse cannot render makes the request ineligible, and an arm built over one
// refuses to run: neither may answer with the filter left out, which is what this surface did for
// every filter until 15-11-2026.
func TestEventPropertyArmNeverRunsOverAFilterThatDidNotCompile(t *testing.T) {
	filters := []database.DimensionFilter{{Dimension: "device", Operator: "is", Values: []string{"mobile"}}}
	site := &database.Site{}
	now := time.Now()

	// The real compiler first: the request is eligible, and the predicate is the row-level WHERE
	// fragment with one bound value.
	if !chEventPropertiesEligible(context.Background(), fixedImportScope{}, site, now, now, database.PageFilters{Dimensions: filters}) {
		t.Fatal("a filter the compiler renders must not make the request ineligible")
	}
	where, args, ok := chEventPropertyFilter(database.PageFilters{Dimensions: filters})
	if !ok || !strings.HasPrefix(where, " AND ") || !strings.Contains(where, "device_type") || len(args) != 1 || args[0] != "mobile" {
		t.Fatalf("chEventPropertyFilter = (%q, %v, %v), want a leading \" AND \", the device column and the one value", where, args, ok)
	}
	if where, args, ok := chEventPropertyFilter(database.PageFilters{}); where != "" || args != nil || !ok {
		t.Fatalf("no filters = (%q, %v, %v), want (\"\", nil, true)", where, args, ok)
	}

	// Now a compiler that cannot render the list.
	real := compileDashboardFilter
	compileDashboardFilter = func([]database.DimensionFilter, bool) (CompiledDashboardFilter, bool) {
		return CompiledDashboardFilter{}, false
	}
	t.Cleanup(func() { compileDashboardFilter = real })

	if chEventPropertiesEligible(context.Background(), fixedImportScope{}, site, now, now, database.PageFilters{Dimensions: filters}) {
		t.Error("a filter list that does not compile must make the request ineligible")
	}
	if !chEventPropertiesEligible(context.Background(), fixedImportScope{}, site, now, now, database.PageFilters{}) {
		t.Error("with no filters nothing is compiled, so the request stays eligible")
	}
	if _, err := chEventPropertyKeysArm(nil, "site", "signup", now, now, database.PageFilters{Dimensions: filters})(context.Background()); !errors.Is(err, errCHEventPropertiesFilterNotCompiled) {
		t.Errorf("keys arm over an uncompiled filter: %v, want errCHEventPropertiesFilterNotCompiled", err)
	}
	if _, err := chEventPropertyValuesArm(nil, "site", "signup", "plan", now, now, 20, database.PageFilters{Dimensions: filters})(context.Background()); !errors.Is(err, errCHEventPropertiesFilterNotCompiled) {
		t.Errorf("values arm over an uncompiled filter: %v, want errCHEventPropertiesFilterNotCompiled", err)
	}
}
