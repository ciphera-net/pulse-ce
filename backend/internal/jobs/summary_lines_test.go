package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// The summaries' lines (summary_lines.go): only for a workspace in the summary-lines beta, never holding a summary
// back, their wire keys Iris's.

type fakeLinesReader struct {
	weekly  map[string]WeeklySiteLines
	monthly map[string]MonthlySiteLines
	err     error
	calls   []string // site ids read
}

func (f *fakeLinesReader) WeeklySiteLines(_ context.Context, site *database.Site, _ time.Time) (WeeklySiteLines, error) {
	f.calls = append(f.calls, site.ID)
	return f.weekly[site.ID], f.err
}

func (f *fakeLinesReader) MonthlySiteLines(_ context.Context, site *database.Site, _ time.Time) (MonthlySiteLines, error) {
	f.calls = append(f.calls, site.ID)
	return f.monthly[site.ID], f.err
}

func weeklyLines() *fakeLinesReader {
	return &fakeLinesReader{weekly: map[string]WeeklySiteLines{
		"site-old": {
			Search:           &notifications.SummarySearch{Start: "2026-10-30", End: "2026-11-05", Clicks: 340, ClicksPrevious: 304, TopQuery: "privacy analytics"},
			AutomatedKeptOut: 1240,
			Funnel:           &notifications.SummaryFunnel{Name: "Checkout", Entered: 410, Completed: 13, EnteredPrevious: 420, CompletedPrevious: 10},
		},
	}}
}

func monthlyLines() *fakeLinesReader {
	return &fakeLinesReader{monthly: map[string]MonthlySiteLines{
		"site-old": {
			Uptime:  &notifications.SummaryUptime{UpPercent: 99.98, Outages: 1, DownSeconds: 720},
			TookOff: &notifications.SummaryTookOff{Path: "/blog/x", Visitors: 1240, VisitorsPrevious: 180},
		},
	}}
}

// siteObject is one payload site's JSON object, by site id.
func siteObject(t *testing.T, raw json.RawMessage, siteID string) map[string]any {
	t.Helper()
	var top struct {
		Sites []map[string]any `json:"sites"`
	}
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatal(err)
	}
	for _, s := range top.Sites {
		if s["site_id"] == siteID {
			return s
		}
	}
	t.Fatalf("site %s not in the payload", siteID)
	return nil
}

func keysOf(m any) []string {
	obj, _ := m.(map[string]any)
	out := make([]string, 0, len(obj))
	for k := range obj {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func TestWeeklySummaryLinesOnlyForTheBeta(t *testing.T) {
	for _, beta := range []bool{false, true} {
		store, reader := twoSiteWorkspace()
		j, flags := newWeeklyJob(store, reader, mondaySend)
		lines := weeklyLines()
		j.SetLines(lines)
		if beta {
			flags.SetFor(features.SummaryLines, orgA)
		}
		if err := j.RunOnce(context.Background()); err != nil || len(store.produced) != 1 {
			t.Fatalf("beta %v: %v, %d produced", beta, err, len(store.produced))
		}
		p := store.produced[0]
		if err := notifications.ValidatePayload(notifications.SummaryWeekly, p.raw); err != nil {
			t.Errorf("beta %v: the payload must pass the chokepoint's schema: %v", beta, err)
		}
		old := siteObject(t, p.raw, "site-old")
		for _, key := range []string{"search", "automated_kept_out", "funnel"} {
			if _, has := old[key]; has != beta {
				t.Errorf("beta %v: key %q present %v", beta, key, has)
			}
		}
		// * A site with nothing to say carries no key at all, even in the beta: Iris's schema is closed.
		if keys := keysOf(siteObject(t, p.raw, "site-new")); containsAny(keys, "search", "automated_kept_out", "funnel") {
			t.Errorf("beta %v: site-new keys %v", beta, keys)
		}
		if !beta && len(lines.calls) != 0 {
			t.Errorf("outside the beta the lines were read for %v", lines.calls)
		}
	}
}

func containsAny(keys []string, want ...string) bool {
	for _, k := range keys {
		for _, w := range want {
			if k == w {
				return true
			}
		}
	}
	return false
}

// TestWeeklySummaryLinesKeysMatchIrisSchema pins the lines' wire keys to iris pulse.summary_weekly.v1 (iris#154 and
// #155), whose objects are closed: a renamed or added key here is a 422 there.
func TestWeeklySummaryLinesKeysMatchIrisSchema(t *testing.T) {
	store, reader := twoSiteWorkspace()
	j, flags := newWeeklyJob(store, reader, mondaySend)
	j.SetLines(weeklyLines())
	flags.SetFor(features.SummaryLines, orgA)
	if err := j.RunOnce(context.Background()); err != nil || len(store.produced) != 1 {
		t.Fatalf("%v %d", err, len(store.produced))
	}
	old := siteObject(t, store.produced[0].raw, "site-old")
	if got, want := keysOf(old["search"]), []string{"clicks", "clicks_previous", "end", "start", "top_query"}; !reflect.DeepEqual(got, want) {
		t.Errorf("search keys %v, want %v", got, want)
	}
	if got, want := keysOf(old["funnel"]), []string{"completed", "completed_previous", "entered", "entered_previous", "name"}; !reflect.DeepEqual(got, want) {
		t.Errorf("funnel keys %v, want %v", got, want)
	}
	if n, ok := old["automated_kept_out"].(float64); !ok || n != 1240 {
		t.Errorf("automated_kept_out %v", old["automated_kept_out"])
	}
}

func TestWeeklySummaryLinesAFailedReadStillSends(t *testing.T) {
	store, reader := twoSiteWorkspace()
	j, flags := newWeeklyJob(store, reader, mondaySend)
	flags.SetFor(features.SummaryLines, orgA)
	j.SetLines(&fakeLinesReader{
		weekly: map[string]WeeklySiteLines{"site-old": {
			Funnel: &notifications.SummaryFunnel{Name: "Checkout", Entered: 4, Completed: 1},
			Failed: []string{SummaryLineSearch},
		}},
		err: errors.New("search: connection refused"),
	})
	if err := j.RunOnce(context.Background()); err != nil || len(store.produced) != 1 {
		t.Fatalf("a failed line must not hold the summary back: %v, %d produced", err, len(store.produced))
	}
	old := siteObject(t, store.produced[0].raw, "site-old")
	if _, has := old["search"]; has {
		t.Error("the failed line went out")
	}
	if _, has := old["funnel"]; !has {
		t.Error("the line that read went missing")
	}
}

func TestWeeklySummaryPreviewCarriesTheLines(t *testing.T) {
	store, reader := twoSiteWorkspace()
	j, flags := newWeeklyJob(store, reader, mondaySend)
	j.SetLines(weeklyLines())
	flags.SetFor(features.SummaryLines, orgA)
	pv, err := j.Preview(context.Background(), orgA, time.Time{})
	if err != nil || pv.Payload == nil {
		t.Fatalf("%v %+v", err, pv)
	}
	for _, s := range pv.Payload.Sites {
		if s.SiteID == "site-old" && (s.Search == nil || s.Funnel == nil || s.AutomatedKeptOut != 1240) {
			t.Errorf("the preview (and so the test send) lacks the lines: %+v", s)
		}
	}
}

func TestMonthlySummaryLinesOnlyForTheBetaAndKeysMatchIrisSchema(t *testing.T) {
	for _, beta := range []bool{false, true} {
		store, reader := twoSiteMonthlyWorkspace()
		j, flags := newMonthlyJob(store, reader, decemberFirstSlot)
		lines := monthlyLines()
		j.SetLines(lines)
		if beta {
			flags.SetFor(features.SummaryLines, orgA)
		}
		if err := j.RunOnce(context.Background()); err != nil || len(store.produced) != 1 {
			t.Fatalf("beta %v: %v, %d produced", beta, err, len(store.produced))
		}
		p := store.produced[0]
		if err := notifications.ValidatePayload(notifications.SummaryMonthly, p.raw); err != nil {
			t.Errorf("beta %v: the payload must pass the chokepoint's schema: %v", beta, err)
		}
		old := siteObject(t, p.raw, "site-old")
		for _, key := range []string{"uptime", "took_off"} {
			if _, has := old[key]; has != beta {
				t.Errorf("beta %v: key %q present %v", beta, key, has)
			}
		}
		if !beta {
			if len(lines.calls) != 0 {
				t.Errorf("outside the beta the lines were read for %v", lines.calls)
			}
			continue
		}
		if got, want := keysOf(old["uptime"]), []string{"down_seconds", "outages", "up_percent"}; !reflect.DeepEqual(got, want) {
			t.Errorf("uptime keys %v, want %v", got, want)
		}
		if got, want := keysOf(old["took_off"]), []string{"path", "visitors", "visitors_previous"}; !reflect.DeepEqual(got, want) {
			t.Errorf("took_off keys %v, want %v", got, want)
		}
	}
}
