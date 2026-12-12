package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/botfilter"
	"github.com/ciphera/pulse-backend/internal/database"
)

const (
	sumSite  = "6f1c2c1e-4b7e-4a51-9b40-0c2a9a6d7e11"
	sumOrg   = "0b9e6b2a-3f4d-4c8e-8a1f-5d6c7e8f9a01"
	sumOther = "9d8c7b6a-5f4e-4d3c-8b2a-1f0e9d8c7b6a"
)

type sumSites struct{ site *database.Site }

func (s sumSites) GetSiteByID(_ context.Context, id string) (*database.Site, error) {
	if s.site != nil && s.site.ID == id {
		return s.site, nil
	}
	return nil, nil
}

type sumCounts struct {
	turnedAway map[string][]int64
	earlier    []int64
	err        error
	gotStarts  []time.Time
	gotTo      time.Time
}

func (f *sumCounts) BotFilterTurnedAway(_ context.Context, _ string, starts []time.Time, to time.Time) (map[string][]int64, error) {
	f.gotStarts, f.gotTo = starts, to
	return f.turnedAway, f.err
}

func (f *sumCounts) BotFilterEarlierPageviews(_ context.Context, _ string, _ []time.Time, _ time.Time) ([]int64, error) {
	return f.earlier, f.err
}

type sumHolds struct {
	held        map[string][]int64
	err         error
	gotVerdicts []string
	gotStarts   []time.Time
}

func (f *sumHolds) BotFilterHeld(_ context.Context, _ string, verdicts []string, starts []time.Time, _ time.Time) (map[string][]int64, error) {
	f.gotVerdicts, f.gotStarts = verdicts, starts
	return f.held, f.err
}

// sumRouter mounts the route for a member of orgID's team.
func sumRouter(orgID string, sites SiteAccessStore, counts BotFilterSummaryCounts, holds BotFilterSummaryHolds, now time.Time) *gin.Engine {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.Use(setOrg(orgID))
	r.GET("/sites/:id/bot-filter", BotFilterSummaryHandler(sites, counts, holds, func() time.Time { return now }))
	return r
}

func sumGet(r *gin.Engine, path string) (int, string) {
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec.Code, rec.Body.String()
}

func sumSite1() *database.Site {
	org := sumOrg
	return &database.Site{ID: sumSite, OrganizationID: &org, FilterBots: true}
}

var sumNow = time.Date(2026, 11, 26, 1, 10, 30, 0, time.UTC)

func TestBotFilterSummaryCountsEachRuleAtItsMomentsAndKeepsTheUnitsApart(t *testing.T) {
	counts := &sumCounts{
		turnedAway: map[string][]int64{
			"bot_known_bot":         {10, 107, 900},
			"bot_automation":        {0, 42, 300},
			"bot_datacenter":        {5, 85, 400},
			"bot_impossible_device": {1, 25, 100},
			"bot_from_a_newer_rule": {99, 99, 99}, // a newer deploy's rule: left out
		},
		earlier: []int64{75, 238, 1202},
	}
	holds := &sumHolds{held: map[string][]int64{
		botfilter.NoSignOfLife.VerdictID():     {4, 79, 88},
		botfilter.ClockMismatch.VerdictID():    {1, 3, 13},
		botfilter.Datacenter.VerdictID():       {2, 3, 6},
		botfilter.ImpossibleDevice.VerdictID(): {0, 1, 10},
		botfilter.ManualVerdictID():            {0, 2, 2},
		"":                                     {7, 32, 748},
	}}
	code, body := sumGet(sumRouter(sumOrg, sumSites{sumSite1()}, counts, holds, sumNow), "/sites/"+sumSite+"/bot-filter")
	if code != http.StatusOK {
		t.Fatalf("status %d: %s", code, body)
	}
	var got BotFilterSummary
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatal(err)
	}

	// The windows end at the end of the current UTC hour and start on the hour, and the readers are asked exactly
	// those bounds.
	end := time.Date(2026, 11, 26, 2, 0, 0, 0, time.UTC)
	wantStarts := []time.Time{end.Add(-24 * time.Hour), end.Add(-7 * 24 * time.Hour), end.Add(-90 * 24 * time.Hour)}
	if !counts.gotTo.Equal(end) {
		t.Errorf("end: got %s, want %s", counts.gotTo, end)
	}
	for i, w := range []string{"24h", "7d", "90d"} {
		if got.Windows[i].Window != w || !got.Windows[i].From.Equal(wantStarts[i]) || !got.Windows[i].To.Equal(end) {
			t.Errorf("window %d: got %s [%s, %s)", i, got.Windows[i].Window, got.Windows[i].From, got.Windows[i].To)
		}
		if !counts.gotStarts[i].Equal(wantStarts[i]) || !holds.gotStarts[i].Equal(wantStarts[i]) {
			t.Errorf("window %d: the readers were asked another start", i)
		}
	}
	if !got.FilterBots {
		t.Error("filter_bots: the site's setting is on")
	}
	if len(holds.gotVerdicts) != len(botfilter.Rules)+1 || holds.gotVerdicts[len(holds.gotVerdicts)-1] != botfilter.ManualVerdictID() {
		t.Errorf("the held read must be given every rule's verdict id and the manual one: %v", holds.gotVerdicts)
	}

	week := got.Windows[1]
	row := func(rule string) BotFilterSummaryRule {
		for _, r := range week.Rules {
			if r.Rule == rule {
				return r
			}
		}
		t.Fatalf("no row for %s", rule)
		return BotFilterSummaryRule{}
	}
	num := func(p *int64) string {
		if p == nil {
			return "null"
		}
		b, _ := json.Marshal(*p)
		return string(b)
	}
	for _, c := range []struct{ rule, pv, visits string }{
		{"known_bot", "107", "null"},
		{"automation", "42", "null"},
		{"datacenter", "85", "3"},
		{"impossible_device", "25", "1"},
		{"repeated_fingerprint", "null", "0"},
		{"no_sign_of_life", "null", "79"},
		{"clock_mismatch", "null", "3"},
		{"manual", "null", "2"},
		{"earlier", "238", "32"},
	} {
		r := row(c.rule)
		if num(r.PageViews) != c.pv || num(r.Visits) != c.visits {
			t.Errorf("%s: got %s page views, %s visits; want %s, %s", c.rule, num(r.PageViews), num(r.Visits), c.pv, c.visits)
		}
	}
	// After the rules, in the bot filter's order, come the manual holds, then the previous filter's row.
	if n := len(week.Rules); n != len(botfilter.Rules)+2 || week.Rules[n-2].Rule != "manual" || week.Rules[n-1].Rule != "earlier" {
		t.Errorf("rows: got %d, the last two %q, %q", n, week.Rules[n-2].Rule, week.Rules[n-1].Rule)
	}
	for i, r := range botfilter.Rules {
		if week.Rules[i].Rule != string(r) {
			t.Errorf("row %d: got %s, want %s", i, week.Rules[i].Rule, r)
		}
	}
	// Totals: each unit summed on its own, the newer rule's count left out.
	if week.PageViews != 107+42+85+25+238 || week.Visits != 3+1+0+79+3+2+32 {
		t.Errorf("7 days: got %d page views, %d visits", week.PageViews, week.Visits)
	}
	if got.Windows[2].PageViews != 900+300+400+100+1202 || got.Windows[2].Visits != 6+10+88+13+2+748 {
		t.Errorf("90 days: got %d page views, %d visits", got.Windows[2].PageViews, got.Windows[2].Visits)
	}
	// A rule that never judges at a moment says null, never 0, on the wire.
	if !strings.Contains(body, `{"rule":"no_sign_of_life","page_views":null,"visits":79}`) {
		t.Errorf("no_sign_of_life on the wire: %s", body)
	}
}

func TestBotFilterSummaryAnswersZeroWhenNothingWasFiltered(t *testing.T) {
	code, body := sumGet(sumRouter(sumOrg, sumSites{sumSite1()}, &sumCounts{}, &sumHolds{}, sumNow), "/sites/"+sumSite+"/bot-filter")
	if code != http.StatusOK {
		t.Fatalf("status %d: %s", code, body)
	}
	var got BotFilterSummary
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatal(err)
	}
	for _, w := range got.Windows {
		if w.PageViews != 0 || w.Visits != 0 {
			t.Errorf("%s: got %d, %d", w.Window, w.PageViews, w.Visits)
		}
		for _, r := range w.Rules {
			if (r.PageViews != nil && *r.PageViews != 0) || (r.Visits != nil && *r.Visits != 0) {
				t.Errorf("%s %s: not zero", w.Window, r.Rule)
			}
		}
	}
}

func TestBotFilterSummaryIsForTheSitesTeamOnly(t *testing.T) {
	counts, holds := &sumCounts{}, &sumHolds{}
	if code, _ := sumGet(sumRouter(sumOther, sumSites{sumSite1()}, counts, holds, sumNow), "/sites/"+sumSite+"/bot-filter"); code != http.StatusForbidden {
		t.Errorf("another team: got %d, want 403", code)
	}
	if code, _ := sumGet(sumRouter(sumOrg, sumSites{}, counts, holds, sumNow), "/sites/"+sumSite+"/bot-filter"); code != http.StatusNotFound {
		t.Errorf("no such site: got %d, want 404", code)
	}
	if code, _ := sumGet(sumRouter(sumOrg, sumSites{sumSite1()}, counts, holds, sumNow), "/sites/not-a-uuid/bot-filter"); code != http.StatusBadRequest {
		t.Errorf("not a uuid: got %d, want 400", code)
	}
	if counts.gotStarts != nil || holds.gotStarts != nil {
		t.Error("a refused request read the counts")
	}
}

func TestBotFilterSummaryFailsVisiblyAndSaysNothingOfTheCause(t *testing.T) {
	cause := errors.New("dial tcp 10.0.0.1:9000: connection refused")
	for name, c := range map[string]struct {
		counts BotFilterSummaryCounts
		holds  BotFilterSummaryHolds
		want   int
	}{
		"postgres":         {&sumCounts{err: cause}, &sumHolds{}, http.StatusInternalServerError},
		"clickhouse":       {&sumCounts{}, &sumHolds{err: cause}, http.StatusInternalServerError},
		"no clickhouse":    {&sumCounts{}, nil, http.StatusServiceUnavailable},
		"typed nil holder": {&sumCounts{}, BotFilterSummaryHolds(nil), http.StatusServiceUnavailable},
	} {
		code, body := sumGet(sumRouter(sumOrg, sumSites{sumSite1()}, c.counts, c.holds, sumNow), "/sites/"+sumSite+"/bot-filter")
		if code != c.want {
			t.Errorf("%s: got %d, want %d", name, code, c.want)
		}
		if strings.Contains(body, "10.0.0.1") || strings.Contains(body, "connection refused") {
			t.Errorf("%s: the answer names the cause: %s", name, body)
		}
	}
}

// The rows by rule are every team's, as the totals are: no flag decides them.
func TestBotFilterSummaryServesTheRowsToEveryTeam(t *testing.T) {
	counts := &sumCounts{turnedAway: map[string][]int64{"bot_known_bot": {1, 2, 3}}, earlier: []int64{4, 5, 6}}
	holds := &sumHolds{held: map[string][]int64{botfilter.NoSignOfLife.VerdictID(): {7, 8, 9}}}
	code, body := sumGet(sumRouter(sumOrg, sumSites{sumSite1()}, counts, holds, sumNow), "/sites/"+sumSite+"/bot-filter")
	if code != http.StatusOK {
		t.Fatalf("status %d: %s", code, body)
	}
	var got BotFilterSummary
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatal(err)
	}
	for _, w := range got.Windows {
		if len(w.Rules) == 0 {
			t.Errorf("window %s carries no rows", w.Window)
		}
	}
	if got.Windows[1].PageViews != 2+5 || got.Windows[1].Visits != 8 {
		t.Errorf("7 days: %+v", got.Windows[1])
	}
}
