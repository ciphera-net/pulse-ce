package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// The changes Analyst noticed in the weekly summary (options round B4, ruled 14-11-2026; design
// an internal note §6 and §11): the summary runs the watcher first for the
// workspace's week, then states the week's findings under its heading. The watcher never stops a summary.

type fakeWeeklyAnalyst struct {
	reader   *fakeWeeklyReader
	prepared [][]string // the site ids of each PrepareSummaryWeek
	weeks    []time.Time
	readsAt  []int // how many weeks the reader had read when each PrepareSummaryWeek ran
	prepErr  error
	findings []database.AnalystWatchFinding
	readErr  error
}

func siteIDs(sites []*database.Site) []string {
	out := make([]string, 0, len(sites))
	for _, s := range sites {
		out = append(out, s.ID)
	}
	sort.Strings(out)
	return out
}

func (a *fakeWeeklyAnalyst) PrepareSummaryWeek(_ context.Context, sites []*database.Site, week time.Time) error {
	a.prepared = append(a.prepared, siteIDs(sites))
	a.weeks = append(a.weeks, week)
	a.readsAt = append(a.readsAt, len(a.reader.weeks))
	return a.prepErr
}

func (a *fakeWeeklyAnalyst) SummaryWeekFindings(_ context.Context, sites []*database.Site, week time.Time) ([]database.AnalystWatchFinding, error) {
	if a.readErr != nil {
		return nil, a.readErr
	}
	return a.findings, nil
}

// mondaySend is the two-site Brussels workspace's slot: Monday 09-11-2026 08:00 Brussels, the week of 02-11.
var mondaySend = time.Date(2026, 11, 9, 7, 30, 0, 0, time.UTC)

func sentPayload(t *testing.T, store *fakeWeeklyStore) notifications.SummaryWeeklyPayload {
	t.Helper()
	if len(store.produced) != 1 {
		t.Fatalf("want one summary produced, got %d", len(store.produced))
	}
	var p notifications.SummaryWeeklyPayload
	if err := json.Unmarshal(store.produced[0].raw, &p); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestWeeklySummaryStatesTheChangesAnalystNoticed(t *testing.T) {
	store, reader := twoSiteWorkspace()
	j, _ := newWeeklyJob(store, reader, mondaySend)
	a := &fakeWeeklyAnalyst{reader: reader, findings: []database.AnalystWatchFinding{
		{ID: "7a1e2f3c-1111-4b6a-9c3d-0123456789ab", SiteID: "site-old", Week: "2026-11-02", Direction: "fall", Visitors: 40, Usual: 171.5, Outcome: "answered"},
	}}
	j.SetAnalyst(a)
	if err := j.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(a.prepared) != 1 || !reflect.DeepEqual(a.prepared[0], []string{"site-new", "site-old"}) || !a.weeks[0].Equal(time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("the watcher runs first for the workspace's week: %v %v", a.prepared, a.weeks)
	}
	if a.readsAt[0] != 0 {
		t.Errorf("the watcher must run before the week is read (the reader had read %d weeks)", a.readsAt[0])
	}
	p := sentPayload(t, store)
	want := []notifications.SummaryWeeklyAnalystChange{{
		SiteID: "site-old", Domain: "old.example", Direction: "fall", Visitors: 40, Usual: 171.5,
		URL: "https://pulse.example/sites/site-old/analyst?finding=7a1e2f3c-1111-4b6a-9c3d-0123456789ab",
	}}
	if !reflect.DeepEqual(p.AnalystChanges, want) {
		t.Errorf("changes %+v, want %+v", p.AnalystChanges, want)
	}
}

func TestWeeklySummaryGoesOutWhenTheWatcherFails(t *testing.T) {
	for _, c := range []struct {
		name string
		a    *fakeWeeklyAnalyst
	}{
		{"it cannot run first", &fakeWeeklyAnalyst{prepErr: errors.New("lock busy"), findings: []database.AnalystWatchFinding{
			{ID: "f1", SiteID: "site-old", Direction: "fall", Visitors: 40, Usual: 100}}}},
		{"its findings cannot be read", &fakeWeeklyAnalyst{readErr: errors.New("db down")}},
	} {
		t.Run(c.name, func(t *testing.T) {
			store, reader := twoSiteWorkspace()
			j, _ := newWeeklyJob(store, reader, mondaySend)
			c.a.reader = reader
			j.SetAnalyst(c.a)
			if err := j.RunOnce(context.Background()); err != nil {
				t.Fatal(err)
			}
			p := sentPayload(t, store)
			if len(p.Sites) != 2 {
				t.Fatalf("the summary goes out whole: %d sites", len(p.Sites))
			}
			if c.a.prepErr != nil && len(p.AnalystChanges) != 1 {
				t.Errorf("a watcher that could not run first still has its findings read: %+v", p.AnalystChanges)
			}
			if c.a.readErr != nil && p.AnalystChanges != nil {
				t.Errorf("no changes when they cannot be read: %+v", p.AnalystChanges)
			}
		})
	}
}

func TestWeeklySummaryStatesOnlyWhatItCan(t *testing.T) {
	store, reader := twoSiteWorkspace()
	j, _ := newWeeklyJob(store, reader, mondaySend)
	a := &fakeWeeklyAnalyst{reader: reader, findings: []database.AnalystWatchFinding{
		{ID: "theirs", SiteID: "site-of-another-workspace", Direction: "fall", Visitors: 40, Usual: 100},
		{ID: "sideways", SiteID: "site-old", Direction: "sideways", Visitors: 40, Usual: 100},
		{ID: "no-usual", SiteID: "site-old", Direction: "fall", Visitors: 40, Usual: 0},
	}}
	for i := 0; i < WeeklySummaryMaxSites+2; i++ {
		a.findings = append(a.findings, database.AnalystWatchFinding{ID: fmt.Sprintf("f%d", i), SiteID: "site-new", Direction: "rise", Visitors: 300, Usual: 120})
	}
	j.SetAnalyst(a)
	if err := j.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	p := sentPayload(t, store)
	if len(p.AnalystChanges) != WeeklySummaryMaxSites {
		t.Fatalf("at most %d changes (Iris's maxItems), got %d", WeeklySummaryMaxSites, len(p.AnalystChanges))
	}
	for _, c := range p.AnalystChanges {
		if c.SiteID != "site-new" || c.Domain != "new.example" {
			t.Errorf("a change the summary cannot state slipped in: %+v", c)
		}
	}
}

func TestWeeklySummaryWithoutChangesSendsNoKey(t *testing.T) {
	store, reader := twoSiteWorkspace()
	j, _ := newWeeklyJob(store, reader, mondaySend)
	j.SetAnalyst(&fakeWeeklyAnalyst{reader: reader})
	if err := j.RunOnce(context.Background()); err != nil || len(store.produced) != 1 {
		t.Fatalf("%v %d", err, len(store.produced))
	}
	var top map[string]any
	if err := json.Unmarshal(store.produced[0].raw, &top); err != nil {
		t.Fatal(err)
	}
	// * omitempty is load-bearing: an Iris older than the field refuses any payload that carries it.
	if _, ok := top["analyst_changes"]; ok {
		t.Errorf("a week without changes must not send the key: %s", store.produced[0].raw)
	}
}

// TestWeeklySummaryAnalystKeysMatchIrisSchema pins a change's wire keys to iris pulse.summary_weekly.v1's
// analyst_changes items, whose objects are closed: a renamed or added key here is a 422 there.
func TestWeeklySummaryAnalystKeysMatchIrisSchema(t *testing.T) {
	store, reader := twoSiteWorkspace()
	j, _ := newWeeklyJob(store, reader, mondaySend)
	j.SetAnalyst(&fakeWeeklyAnalyst{reader: reader, findings: []database.AnalystWatchFinding{
		{ID: "f1", SiteID: "site-old", Direction: "fall", Visitors: 40, Usual: 100},
	}})
	if err := j.RunOnce(context.Background()); err != nil || len(store.produced) != 1 {
		t.Fatalf("%v %d", err, len(store.produced))
	}
	var top map[string]any
	if err := json.Unmarshal(store.produced[0].raw, &top); err != nil {
		t.Fatal(err)
	}
	change := top["analyst_changes"].([]any)[0].(map[string]any)
	var keys []string
	for k := range change {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if !reflect.DeepEqual(keys, []string{"direction", "domain", "site_id", "url", "usual", "visitors"}) {
		t.Errorf("change keys %v", keys)
	}
}
