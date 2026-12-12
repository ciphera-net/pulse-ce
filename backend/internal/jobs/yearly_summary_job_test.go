package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/features/featurestest"
	"github.com/ciphera/pulse-backend/internal/messaging"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

// The yearly summary's tests follow the monthly's (monthly_summary_job_test.go, whose helpers they share: the two
// workspace ids, weeklySite, mustLoc), with the calendar year in place of the month.

// ── fakes ──

type yearlyProduce struct {
	org     string
	typ     notifications.NotificationType
	payload notifications.SummaryYearlyPayload
	raw     json.RawMessage
	link    string
	opts    messaging.ProduceOpts
}

type fakeYearlyStore struct {
	mu         sync.Mutex
	sites      []*database.Site
	rows       map[string]database.YearlySummaryRow
	finished   map[string]string // org|year → status
	sitesSent  map[string]int
	members    map[string][]string
	listedFrom []time.Time // the look-back of every ListYearlySummaries
	produced   []yearlyProduce
	produceErr error
}

func newFakeYearlyStore(sites ...*database.Site) *fakeYearlyStore {
	return &fakeYearlyStore{sites: sites, rows: map[string]database.YearlySummaryRow{}, finished: map[string]string{},
		sitesSent: map[string]int{}, members: map[string][]string{}}
}

func (f *fakeYearlyStore) ListWeeklySummarySites(context.Context) ([]*database.Site, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := append([]*database.Site(nil), f.sites...)
	sort.SliceStable(out, func(a, b int) bool {
		if *out[a].OrganizationID != *out[b].OrganizationID {
			return *out[a].OrganizationID < *out[b].OrganizationID
		}
		return out[a].CreatedAt.Before(out[b].CreatedAt)
	})
	return out, nil
}

func (f *fakeYearlyStore) ListYearlySummaries(_ context.Context, from time.Time) ([]database.YearlySummaryRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listedFrom = append(f.listedFrom, from)
	var out []database.YearlySummaryRow
	for _, r := range f.rows {
		if !r.YearStart.Before(time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, time.UTC)) {
			out = append(out, r)
		}
	}
	return out, nil
}

// ClaimYearlySummary mirrors the SQL: insert, or take over a claimed row whose claim is older than staleBefore.
func (f *fakeYearlyStore) ClaimYearlySummary(_ context.Context, orgID string, year, now, staleBefore time.Time) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	k := yearlyKey(orgID, year)
	if r, ok := f.rows[k]; ok {
		if r.Status != database.YearlySummaryClaimed || !r.ClaimedAt.Before(staleBefore) {
			return false, nil
		}
	}
	f.rows[k] = database.YearlySummaryRow{OrganizationID: orgID, YearStart: year, Status: database.YearlySummaryClaimed, ClaimedAt: now}
	return true, nil
}

func (f *fakeYearlyStore) FinishYearlySummary(_ context.Context, orgID string, year time.Time, status string, sites int, _ time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	k := yearlyKey(orgID, year)
	r, ok := f.rows[k]
	if !ok || r.Status != database.YearlySummaryClaimed {
		return nil
	}
	r.Status = status
	f.rows[k] = r
	f.finished[k] = status
	f.sitesSent[k] = sites
	return nil
}

func (f *fakeYearlyStore) CurrentOrgMembers(_ context.Context, orgID string, userIDs []string) ([]string, error) {
	var out []string
	for _, u := range userIDs {
		for _, m := range f.members[orgID] {
			if m == u {
				out = append(out, u)
			}
		}
	}
	return out, nil
}

func (f *fakeYearlyStore) CreateAndFanoutEvent(_ context.Context, org string, typ notifications.NotificationType, payload json.RawMessage, link, _ *string, opts messaging.ProduceOpts) (string, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.produceErr != nil {
		return "", 0, f.produceErr
	}
	var p notifications.SummaryYearlyPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		return "", 0, err
	}
	f.produced = append(f.produced, yearlyProduce{org: org, typ: typ, payload: p, raw: payload, link: *link, opts: opts})
	return "evt", 1, nil
}

type fakeYearlyReader struct {
	numbers map[string]YearlySiteNumbers
	err     error
	years   []time.Time
}

func (r *fakeYearlyReader) YearlySiteNumbers(_ context.Context, site *database.Site, year time.Time) (YearlySiteNumbers, error) {
	r.years = append(r.years, year)
	if r.err != nil {
		return YearlySiteNumbers{}, r.err
	}
	return r.numbers[site.ID], nil
}

// yearlyFloor is the floor of every test below that does not name its own.
var yearlyFloor = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

// newYearlyJob returns a job with fake feature flags whose beta is on for both test workspaces, as a Ciphera
// workspace's is.
func newYearlyJob(store *fakeYearlyStore, reader *fakeYearlyReader, now time.Time) (*YearlySummaryJob, *featurestest.Fake) {
	j := NewYearlySummaryJob(store, reader, nil, YearlySummaryConfig{NotBefore: yearlyFloor, FrontendURL: "https://pulse.example/"}, func() time.Time { return now })
	flags := featurestest.New()
	flags.SetFor(features.YearlySummary, orgA, orgB)
	j.SetFlags(flags)
	return j, flags
}

// The first slot: 1 January 2027, 08:00 in Brussels (CET, 07:00 UTC), summarising 2026.
var (
	yearFirstSlot = time.Date(2027, 1, 1, 7, 30, 0, 0, time.UTC) // 08:30 in Brussels
	year2026      = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
)

// ── the schedule ──

func TestYearlySlot(t *testing.T) {
	brussels := mustLoc(t, "Europe/Brussels")
	la := mustLoc(t, "America/Los_Angeles")
	honolulu := mustLoc(t, "Pacific/Honolulu")
	kiritimati := mustLoc(t, "Pacific/Kiritimati") // UTC+14
	for _, tc := range []struct {
		now        time.Time
		loc        *time.Location
		slot, year string
	}{
		{time.Date(2027, 1, 1, 7, 0, 0, 0, time.UTC), brussels, "2027-01-01T08:00:00+01:00", "2026-01-01"},
		{time.Date(2027, 1, 1, 6, 59, 59, 0, time.UTC), brussels, "2026-01-01T08:00:00+01:00", "2025-01-01"},
		{time.Date(2027, 7, 1, 12, 0, 0, 0, time.UTC), brussels, "2027-01-01T08:00:00+01:00", "2026-01-01"},
		{time.Date(2027, 12, 31, 22, 59, 0, 0, time.UTC), brussels, "2027-01-01T08:00:00+01:00", "2026-01-01"}, // 31 December, 23:59 local
		{time.Date(2028, 1, 1, 7, 0, 0, 0, time.UTC), brussels, "2028-01-01T08:00:00+01:00", "2027-01-01"},
		// Los Angeles: 08:00 PST is 16:00 UTC.
		{time.Date(2027, 1, 1, 15, 59, 0, 0, time.UTC), la, "2026-01-01T08:00:00-08:00", "2025-01-01"},
		{time.Date(2027, 1, 1, 16, 0, 0, 0, time.UTC), la, "2027-01-01T08:00:00-08:00", "2026-01-01"},
		// Honolulu, the far west (UTC-10): 08:00 is 18:00 UTC.
		{time.Date(2027, 1, 1, 17, 59, 0, 0, time.UTC), honolulu, "2026-01-01T08:00:00-10:00", "2025-01-01"},
		{time.Date(2027, 1, 1, 18, 0, 0, 0, time.UTC), honolulu, "2027-01-01T08:00:00-10:00", "2026-01-01"},
		// Kiritimati, the far east (UTC+14): 1 January 08:00 is 31 December 18:00 UTC, the year before in UTC.
		{time.Date(2026, 12, 31, 17, 59, 0, 0, time.UTC), kiritimati, "2026-01-01T08:00:00+14:00", "2025-01-01"},
		{time.Date(2026, 12, 31, 18, 0, 0, 0, time.UTC), kiritimati, "2027-01-01T08:00:00+14:00", "2026-01-01"},
	} {
		slot, year := YearlySlot(tc.now, tc.loc)
		if got := slot.Format(time.RFC3339); got != tc.slot {
			t.Errorf("now %s in %s: slot %s, want %s", tc.now.Format(time.RFC3339), tc.loc, got, tc.slot)
		}
		if got := year.Format("2006-01-02"); got != tc.year || year.Location() != time.UTC {
			t.Errorf("now %s in %s: year %s (%s), want %s", tc.now.Format(time.RFC3339), tc.loc, got, year.Location(), tc.year)
		}
	}
}

// TestYearlyDueWaitsForEverySitesYear: a site west of the oldest one finishes its year later, and the email waits for
// it, so no number in it covers a partial year; a site east of it finishes earlier and never delays anything.
func TestYearlyDueWaitsForEverySitesYear(t *testing.T) {
	brussels := mustLoc(t, "Europe/Brussels")
	slot, year := YearlySlot(yearFirstSlot, brussels)
	sites := []*database.Site{
		monthlySite("s1", orgA, "a.example", "Europe/Brussels", time.Unix(0, 0)),
		monthlySite("s2", orgA, "b.example", "America/Los_Angeles", time.Unix(1, 0)),
		monthlySite("s3", orgA, "c.example", "Asia/Tokyo", time.Unix(2, 0)),
	}
	if got := yearlyDue(slot, year, sites).UTC(); !got.Equal(time.Date(2027, 1, 1, 8, 0, 0, 0, time.UTC)) {
		t.Errorf("due %s, want Los Angeles' 1 January 00:00 (08:00 UTC)", got)
	}
	if got := yearlyDue(slot, year, []*database.Site{sites[0], sites[2]}).UTC(); !got.Equal(time.Date(2027, 1, 1, 7, 0, 0, 0, time.UTC)) {
		t.Errorf("Brussels and Tokyo: due %s, want the slot (07:00 UTC)", got)
	}
}

func TestYearlyDedupKey(t *testing.T) {
	for _, tc := range []struct {
		year time.Time
		want string
	}{
		{year2026, "summary_yearly:" + orgA + ":2026"},
		{time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), "summary_yearly:" + orgA + ":2027"},
	} {
		if got := summaryYearlyDedupKey(orgA, tc.year); got != tc.want {
			t.Errorf("dedup key %q, want %q", got, tc.want)
		}
	}
}

// TestYearlyLookBackReachesTheJudgedYear: at the last minute before the next slot the judged year started the longest
// ago. Over ten years and eight zones (the far east and far west included), the look-back must reach every judged
// year's first day.
func TestYearlyLookBackReachesTheJudgedYear(t *testing.T) {
	var worst time.Duration
	for _, name := range []string{"UTC", "Europe/Brussels", "America/Los_Angeles", "Pacific/Honolulu", "Pacific/Kiritimati", "Asia/Tokyo", "Australia/Sydney", "Pacific/Pago_Pago"} {
		loc := mustLoc(t, name)
		for y := 2026; y < 2036; y++ {
			// One minute before the slot of year y+1: the slot judged is still the one of year y.
			next := time.Date(y+1, 1, 1, yearlySummarySendHour, 0, 0, 0, loc).Add(-time.Minute)
			_, year := YearlySlot(next, loc)
			if back := next.Sub(year); back > worst {
				worst = back
			}
			// ListYearlySummaries is bounded below by the DATE of now - lookBackDays.
			from := next.AddDate(0, 0, -yearlySummaryLookBackDays)
			if floor := time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, time.UTC); floor.After(year) {
				t.Errorf("%s %d: the look-back starts %s, after the judged year %s", name, y, floor.Format("2006-01-02"), year.Format("2006-01-02"))
			}
		}
	}
	if days := worst.Hours() / 24; days > float64(yearlySummaryLookBackDays)-10 || days < 725 {
		t.Errorf("the judged year starts up to %.2f days before now; the look-back is %d (a margin of at least 10 days, and the arithmetic in its comment)", days, yearlySummaryLookBackDays)
	}
}

// ── the pass ──

func twoSiteYearlyWorkspace() (*fakeYearlyStore, *fakeYearlyReader) {
	store := newFakeYearlyStore(
		monthlySite("site-old", orgA, "old.example", "Europe/Brussels", time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)),
		monthlySite("site-new", orgA, "new.example", "Europe/Brussels", time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)),
	)
	nov4 := time.Date(2026, 11, 4, 0, 0, 0, 0, time.UTC)
	reader := &fakeYearlyReader{numbers: map[string]YearlySiteNumbers{
		"site-old": {Visitors: 400, Pageviews: 900,
			TopPages: []string{"/", "/a", "/b", "/c"}, TopSources: []YearlySource{{"Google", 200}, {"Direct", 100}, {"news.ycombinator.com", 50}, {"Bing", 10}},
			BusiestMonth: &YearlyBusiestMonth{Month: time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC), Visitors: 90}},
		"site-new": {Visitors: 3000, Pageviews: 7000,
			TopPages: []string{"/"}, TopSources: []YearlySource{{"Shared Link", 2}},
			FirstDay: &nov4, BusiestMonth: &YearlyBusiestMonth{Month: time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), Visitors: 1800}},
	}}
	return store, reader
}

func TestYearlySummarySendsOnceAfterTheSlot(t *testing.T) {
	store, reader := twoSiteYearlyWorkspace()
	j, _ := newYearlyJob(store, reader, yearFirstSlot)
	if err := j.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(store.produced) != 1 {
		t.Fatalf("produced %d events, want 1", len(store.produced))
	}
	p := store.produced[0]
	if p.org != orgA || p.typ != notifications.SummaryYearly {
		t.Errorf("event %s %s", p.org, p.typ)
	}
	if p.opts.DedupKey != "summary_yearly:"+orgA+":2026" || len(p.opts.Recipients) != 0 {
		t.Errorf("one fan-out event keyed by workspace and year: %+v", p.opts)
	}
	if err := notifications.ValidatePayload(notifications.SummaryYearly, p.raw); err != nil {
		t.Errorf("the payload must pass the chokepoint's schema: %v", err)
	}
	pl := p.payload
	if pl.YearStart != "2026-01-01" || pl.YearEnd != "2026-12-31" || pl.MoreSites != 0 || pl.DashboardURL != "https://pulse.example/sites" || p.link != pl.DashboardURL {
		t.Errorf("payload head: %+v link %q", pl, p.link)
	}
	if len(pl.Sites) != 2 || pl.Sites[0].Domain != "new.example" || pl.Sites[1].Domain != "old.example" {
		t.Fatalf("sites must be ordered by visitors: %+v", pl.Sites)
	}
	old, fresh := pl.Sites[1], pl.Sites[0]
	if old.URL != "https://pulse.example/sites/site-old?end=2026-12-31&period=custom&start=2026-01-01" {
		t.Errorf("site url %q", old.URL)
	}
	if !reflect.DeepEqual(old.TopPages, []string{"/", "/a", "/b"}) {
		t.Errorf("top pages capped at three: %v", old.TopPages)
	}
	wantSources := []notifications.SummaryYearlySource{
		{Label: "Google", Kind: "favicon", Domain: "google.com", Visitors: 200},
		{Label: "Direct", Kind: "direct", Domain: "", Visitors: 100},
		{Label: "Hacker News", Kind: "favicon", Domain: "news.ycombinator.com", Visitors: 50},
	}
	if !reflect.DeepEqual(old.TopSources, wantSources) {
		t.Errorf("sources %+v", old.TopSources)
	}
	if old.Visitors != 400 || old.Pageviews != 900 {
		t.Errorf("counts as measured: %+v", old)
	}
	if old.FirstDay != nil || old.BusiestMonth == nil || old.BusiestMonth.Month != "2026-03-01" || old.BusiestMonth.Visitors != 90 {
		t.Errorf("the old site: no first day, busiest March: %+v", old)
	}
	if fresh.FirstDay == nil || *fresh.FirstDay != "2026-11-04" || fresh.BusiestMonth == nil || fresh.BusiestMonth.Month != "2026-12-01" {
		t.Errorf("the new site: first day and busiest month: %+v", fresh)
	}
	for _, y := range reader.years {
		if y.Format("2006-01-02") != "2026-01-01" {
			t.Errorf("read year %s", y)
		}
	}
	k := yearlyKey(orgA, year2026)
	if store.finished[k] != database.YearlySummarySent || store.sitesSent[k] != 2 {
		t.Errorf("the year must be recorded sent with its two sites: %v %v", store.finished, store.sitesSent)
	}
	reads := len(reader.years)
	if err := j.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(store.produced) != 1 || len(reader.years) != reads {
		t.Errorf("a finished year is never read or sent again: %d events, %d reads", len(store.produced), len(reader.years))
	}
}

// TestYearlySummaryPayloadKeysMatchIrisSchema pins the wire keys to iris pulse.summary_yearly.v1, whose objects are
// closed: a renamed or added key here is a 422 there. The optional facts are present when set and ABSENT otherwise.
func TestYearlySummaryPayloadKeysMatchIrisSchema(t *testing.T) {
	store, reader := twoSiteYearlyWorkspace()
	j, _ := newYearlyJob(store, reader, yearFirstSlot)
	if err := j.RunOnce(context.Background()); err != nil || len(store.produced) != 1 {
		t.Fatalf("%v %d", err, len(store.produced))
	}
	var top map[string]any
	if err := json.Unmarshal(store.produced[0].raw, &top); err != nil {
		t.Fatal(err)
	}
	keys := func(m map[string]any) []string {
		var k []string
		for key := range m {
			k = append(k, key)
		}
		sort.Strings(k)
		return k
	}
	if got := keys(top); !reflect.DeepEqual(got, []string{"dashboard_url", "more_sites", "sites", "year_end", "year_start"}) {
		t.Errorf("top-level keys %v", got)
	}
	sites := top["sites"].([]any)
	full := sites[0].(map[string]any) // new.example: both facts
	if got := keys(full); !reflect.DeepEqual(got, []string{"busiest_month", "domain", "first_day", "pageviews", "site_id", "top_pages", "top_sources", "url", "visitors"}) {
		t.Errorf("site keys with both facts %v", got)
	}
	if got := keys(full["busiest_month"].(map[string]any)); !reflect.DeepEqual(got, []string{"month", "visitors"}) {
		t.Errorf("busiest_month keys %v", got)
	}
	bare := sites[1].(map[string]any) // old.example: busiest month only
	if got := keys(bare); !reflect.DeepEqual(got, []string{"busiest_month", "domain", "pageviews", "site_id", "top_pages", "top_sources", "url", "visitors"}) {
		t.Errorf("site keys without first_day %v", got)
	}
	src := full["top_sources"].([]any)[0].(map[string]any)
	if got := keys(src); !reflect.DeepEqual(got, []string{"domain", "kind", "label", "visitors"}) {
		t.Errorf("source keys %v", got)
	}
	// No facts at all: neither key is present, and no *_previous key ever is.
	store, reader = twoSiteYearlyWorkspace()
	reader.numbers = map[string]YearlySiteNumbers{"site-old": {Visitors: 5, Pageviews: 6}}
	j, _ = newYearlyJob(store, reader, yearFirstSlot)
	if err := j.RunOnce(context.Background()); err != nil || len(store.produced) != 1 {
		t.Fatalf("%v %d", err, len(store.produced))
	}
	raw := string(store.produced[0].raw)
	for _, banned := range []string{"first_day", "busiest_month", "_previous"} {
		if strings.Contains(raw, banned) {
			t.Errorf("%q must be absent: %s", banned, raw)
		}
	}
}

func TestYearlySummaryGates(t *testing.T) {
	for _, tc := range []struct {
		name  string
		now   time.Time
		setup func(*YearlySummaryJob, *featurestest.Fake, *fakeYearlyStore)
	}{
		{"before the slot", time.Date(2027, 1, 1, 6, 59, 0, 0, time.UTC), nil},
		{"slot before the floor", time.Date(2026, 6, 1, 7, 30, 0, 0, time.UTC), nil},
		{"past the window, never claimed", time.Date(2027, 1, 2, 7, 30, 0, 0, time.UTC), nil},
		{"finished year", yearFirstSlot, func(_ *YearlySummaryJob, _ *featurestest.Fake, s *fakeYearlyStore) {
			s.rows[yearlyKey(orgA, year2026)] = database.YearlySummaryRow{OrganizationID: orgA, YearStart: year2026, Status: database.YearlySummaryQuiet, ClaimedAt: time.Date(2027, 1, 1, 7, 0, 0, 0, time.UTC)}
		}},
		{"claimed by the other replica 10 minutes ago", yearFirstSlot, func(_ *YearlySummaryJob, _ *featurestest.Fake, s *fakeYearlyStore) {
			s.rows[yearlyKey(orgA, year2026)] = database.YearlySummaryRow{OrganizationID: orgA, YearStart: year2026, Status: database.YearlySummaryClaimed, ClaimedAt: time.Date(2027, 1, 1, 7, 20, 0, 0, time.UTC)}
		}},
		{"beta off for the workspace", yearFirstSlot, func(_ *YearlySummaryJob, f *featurestest.Fake, _ *fakeYearlyStore) {
			f.SetFor(features.YearlySummary, orgB)
		}},
		{"beta off for everybody", yearFirstSlot, func(_ *YearlySummaryJob, f *featurestest.Fake, _ *fakeYearlyStore) {
			f.SetFor(features.YearlySummary)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, reader := twoSiteYearlyWorkspace()
			j, flags := newYearlyJob(store, reader, tc.now)
			var seeded int
			if tc.setup != nil {
				tc.setup(j, flags, store)
				seeded = len(store.rows)
			}
			if err := j.RunOnce(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(store.produced) != 0 || len(reader.years) != 0 {
				t.Errorf("nothing may be read or sent: %d events, %d reads", len(store.produced), len(reader.years))
			}
			if len(store.rows) != seeded {
				t.Errorf("nothing may be claimed: %d rows, %d seeded", len(store.rows), seeded)
			}
			if tc.name == "past the window, never claimed" && len(store.finished) != 0 {
				t.Errorf("a year nobody claimed is not recorded missed: %v", store.finished)
			}
		})
	}
}

// TestYearlySummaryBetaIsPerWorkspace: the beta is asked for each workspace with that workspace as the subject, before
// anything is claimed. A workspace outside it leaves no row and joins when it comes in, inside the window; one whose
// team switched beta features on is in it without being named.
func TestYearlySummaryBetaIsPerWorkspace(t *testing.T) {
	store := newFakeYearlyStore(
		monthlySite("a-site", orgA, "a.example", "Europe/Brussels", time.Unix(0, 0)),
		monthlySite("b-site", orgB, "b.example", "Europe/Brussels", time.Unix(0, 0)),
	)
	reader := &fakeYearlyReader{numbers: map[string]YearlySiteNumbers{"a-site": {Visitors: 5, Pageviews: 9}, "b-site": {Visitors: 7, Pageviews: 11}}}
	j, flags := newYearlyJob(store, reader, yearFirstSlot)
	flags.SetFor(features.YearlySummary, orgB)
	if err := j.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(store.produced) != 1 || store.produced[0].org != orgB {
		t.Fatalf("only the workspace in the beta is sent: %+v", store.produced)
	}
	if _, ok := store.rows[yearlyKey(orgA, year2026)]; ok {
		t.Errorf("a workspace outside the beta leaves no row: %v", store.rows)
	}
	asked := map[string]bool{}
	for _, s := range flags.Seen() {
		asked[s.OrganizationID] = true
		if s.UserID != "" {
			t.Errorf("the beta is a workspace's, never a person's: %+v", s)
		}
	}
	if !asked[orgA] || !asked[orgB] {
		t.Errorf("each workspace is asked for itself: %v", asked)
	}
	// Its team switches beta features on inside the window: the next pass sends it, once.
	optIns := &features.OptIns{}
	optIns.Set(orgA, true)
	flags.SetOptIn(features.YearlySummary, optIns)
	j.now = func() time.Time { return yearFirstSlot.Add(2 * time.Hour) }
	for i := 0; i < 2; i++ {
		if err := j.RunOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if len(store.produced) != 2 || store.produced[1].org != orgA || store.produced[1].opts.DedupKey != "summary_yearly:"+orgA+":2026" {
		t.Errorf("the workspace that came into the beta is sent once: %d events", len(store.produced))
	}
}

func TestYearlySummaryWaitsForAWesternSite(t *testing.T) {
	store, reader := twoSiteYearlyWorkspace()
	store.sites[1].Timezone = "America/Los_Angeles" // the newer site: Brussels still sets the slot
	j, _ := newYearlyJob(store, reader, yearFirstSlot)
	if err := j.RunOnce(context.Background()); err != nil || len(store.produced) != 0 {
		t.Fatalf("Los Angeles' year has not ended at 07:30 UTC: %v, %d events", err, len(store.produced))
	}
	j.now = func() time.Time { return time.Date(2027, 1, 1, 8, 0, 0, 0, time.UTC) }
	if err := j.RunOnce(context.Background()); err != nil || len(store.produced) != 1 {
		t.Fatalf("due at Los Angeles' 1 January 00:00: %v, %d events", err, len(store.produced))
	}
}

func TestYearlySummaryQuietYearSendsNothing(t *testing.T) {
	store, reader := twoSiteYearlyWorkspace()
	reader.numbers = map[string]YearlySiteNumbers{}
	j, _ := newYearlyJob(store, reader, yearFirstSlot)
	if err := j.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(store.produced) != 0 || store.finished[yearlyKey(orgA, year2026)] != database.YearlySummaryQuiet {
		t.Errorf("a year with no visits sends nothing and is recorded quiet: %d events, %v", len(store.produced), store.finished)
	}
}

// TestYearlySummaryDecemberOnly: a workspace whose visits ALL fall in December gets no email (it would repeat
// December's monthly summary) and its year is recorded december_only; one site with visits earlier in the year, or a
// site whose months are unknown, sends.
func TestYearlySummaryDecemberOnly(t *testing.T) {
	dec := YearlySiteNumbers{Visitors: 40, Pageviews: 80, AllVisitsInDecember: true}
	other := YearlySiteNumbers{Visitors: 5, Pageviews: 6}
	for _, tc := range []struct {
		name    string
		numbers map[string]YearlySiteNumbers
		want    string // the recorded status
	}{
		{"every site's visits in December", map[string]YearlySiteNumbers{"site-old": dec, "site-new": dec}, database.YearlySummaryDecemberOnly},
		{"one site in December and an empty one", map[string]YearlySiteNumbers{"site-old": dec}, database.YearlySummaryDecemberOnly},
		{"one site with visits before December", map[string]YearlySiteNumbers{"site-old": dec, "site-new": other}, database.YearlySummarySent},
		{"a site whose months are unknown is not December-only", map[string]YearlySiteNumbers{"site-old": other}, database.YearlySummarySent},
		{"nobody had a visit", map[string]YearlySiteNumbers{}, database.YearlySummaryQuiet},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, reader := twoSiteYearlyWorkspace()
			reader.numbers = tc.numbers
			j, _ := newYearlyJob(store, reader, yearFirstSlot)
			if err := j.RunOnce(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := store.finished[yearlyKey(orgA, year2026)]; got != tc.want {
				t.Errorf("recorded %q, want %q", got, tc.want)
			}
			if sent := len(store.produced) == 1; sent != (tc.want == database.YearlySummarySent) {
				t.Errorf("status %q but %d events", tc.want, len(store.produced))
			}
			if tc.want == database.YearlySummaryDecemberOnly && store.sitesSent[yearlyKey(orgA, year2026)] != 0 {
				t.Errorf("a december_only year lists no site")
			}
			// Finished: the next pass reads and sends nothing.
			reads := len(reader.years)
			if err := j.RunOnce(context.Background()); err != nil || len(reader.years) != reads {
				t.Errorf("a finished year is not read again: %v", err)
			}
		})
	}
}

func TestYearlySummaryStaleClaimIsRetriedAndMissedAfterTheWindow(t *testing.T) {
	stale := func(s *fakeYearlyStore) {
		s.rows[yearlyKey(orgA, year2026)] = database.YearlySummaryRow{OrganizationID: orgA, YearStart: year2026, Status: database.YearlySummaryClaimed, ClaimedAt: time.Date(2027, 1, 1, 7, 0, 0, 0, time.UTC)}
	}
	store, reader := twoSiteYearlyWorkspace()
	stale(store)
	j, _ := newYearlyJob(store, reader, time.Date(2027, 1, 1, 7, 45, 0, 0, time.UTC))
	if err := j.RunOnce(context.Background()); err != nil || len(store.produced) != 1 {
		t.Fatalf("a claim 45 minutes old is taken over: %v, %d events", err, len(store.produced))
	}

	store, reader = twoSiteYearlyWorkspace()
	stale(store)
	j, _ = newYearlyJob(store, reader, time.Date(2027, 1, 2, 7, 30, 0, 0, time.UTC))
	if err := j.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(store.produced) != 0 || store.finished[yearlyKey(orgA, year2026)] != database.YearlySummaryMissed {
		t.Errorf("a claimed year the window closed on is recorded missed and never sent late: %d events, %v", len(store.produced), store.finished)
	}

	// The window is 24 hours from the moment the year is due, not from the slot: a western site's later end moves it.
	store, reader = twoSiteYearlyWorkspace()
	store.sites[1].Timezone = "America/Los_Angeles" // due 08:00 UTC
	j, _ = newYearlyJob(store, reader, time.Date(2027, 1, 2, 7, 30, 0, 0, time.UTC))
	if err := j.RunOnce(context.Background()); err != nil || len(store.produced) != 1 {
		t.Fatalf("23.5 hours after a western site's year ended is still inside the window: %v, %d events", err, len(store.produced))
	}
}

// TestYearlySummaryRecordedLookBackReachesTheJudgedYear: a claim made on 1 January of year Y is still recorded missed
// at the last minute before the slot two years on, when the judged year is the one two years back.
func TestYearlySummaryRecordedLookBackReachesTheJudgedYear(t *testing.T) {
	store, reader := twoSiteYearlyWorkspace()
	y2026 := year2026
	store.rows[yearlyKey(orgA, y2026)] = database.YearlySummaryRow{OrganizationID: orgA, YearStart: y2026, Status: database.YearlySummaryClaimed,
		ClaimedAt: time.Date(2027, 1, 1, 7, 10, 0, 0, time.UTC)}
	now := time.Date(2027, 12, 31, 22, 0, 0, 0, time.UTC) // 23:00 in Brussels: the most recent slot is still 1 January 2027
	j, _ := newYearlyJob(store, reader, now)
	// 2027-01-01's slot summarises 2026, due 2027-01-01T07:00Z: that is the judged year until 1 January 2028.
	if err := j.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if store.finished[yearlyKey(orgA, y2026)] != database.YearlySummaryMissed || len(store.produced) != 0 {
		t.Errorf("a year claimed and never finished is recorded missed for as long as it is the judged one: %v, %d events", store.finished, len(store.produced))
	}
}

func TestYearlySummaryIrisRefusals(t *testing.T) {
	store, reader := twoSiteYearlyWorkspace()
	store.produceErr = &messaging.APIError{Status: 422, Body: messaging.ErrorBody{Error: messaging.ErrorDetail{Code: "payload_invalid", Terminal: true}}}
	j, _ := newYearlyJob(store, reader, yearFirstSlot)
	if err := j.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if store.finished[yearlyKey(orgA, year2026)] != database.YearlySummaryFailed {
		t.Errorf("a terminal refusal is recorded failed: %v", store.finished)
	}

	store, reader = twoSiteYearlyWorkspace()
	store.produceErr = errors.New("connection reset")
	j, _ = newYearlyJob(store, reader, yearFirstSlot)
	if err := j.RunOnce(context.Background()); err == nil {
		t.Fatal("a failed produce must fail the pass")
	}
	if r := store.rows[yearlyKey(orgA, year2026)]; r.Status != database.YearlySummaryClaimed || len(store.finished) != 0 {
		t.Errorf("the year stays claimed for the retry: %+v %v", r, store.finished)
	}

	store, reader = twoSiteYearlyWorkspace()
	reader.err = errors.New("clickhouse unavailable")
	j, _ = newYearlyJob(store, reader, yearFirstSlot)
	if err := j.RunOnce(context.Background()); err == nil || len(store.produced) != 0 || len(store.finished) != 0 {
		t.Errorf("a failed read sends nothing and records nothing: %v %d %v", err, len(store.produced), store.finished)
	}
}

func TestYearlySummaryListsTenSites(t *testing.T) {
	var sites []*database.Site
	numbers := map[string]YearlySiteNumbers{}
	for i := 0; i < 12; i++ {
		id := fmt.Sprintf("site-%02d", i)
		sites = append(sites, monthlySite(id, orgA, id+".example", "UTC", time.Date(2026, 1, 1+i, 0, 0, 0, 0, time.UTC)))
		numbers[id] = YearlySiteNumbers{Visitors: int64(100 + i), Pageviews: int64(200 + i)}
	}
	store := newFakeYearlyStore(sites...)
	j, _ := newYearlyJob(store, &fakeYearlyReader{numbers: numbers}, time.Date(2027, 1, 1, 8, 30, 0, 0, time.UTC))
	if err := j.RunOnce(context.Background()); err != nil || len(store.produced) != 1 {
		t.Fatalf("%v %d", err, len(store.produced))
	}
	p := store.produced[0].payload
	if len(p.Sites) != YearlySummaryMaxSites || p.MoreSites != 2 || p.Sites[0].Domain != "site-11.example" || p.DashboardURL != "https://pulse.example/sites" {
		t.Errorf("ten sites, most visitors first, two more counted: %d %d %s %s", len(p.Sites), p.MoreSites, p.Sites[0].Domain, p.DashboardURL)
	}
	if err := notifications.ValidatePayload(notifications.SummaryYearly, store.produced[0].raw); err != nil {
		t.Error(err)
	}
}

// TestYearlySummaryTiesAreOrderedByDomain: equal visitors list in domain order.
func TestYearlySummaryTiesAreOrderedByDomain(t *testing.T) {
	store := newFakeYearlyStore(
		monthlySite("s-b", orgA, "b.example", "UTC", time.Unix(0, 0)),
		monthlySite("s-a", orgA, "a.example", "UTC", time.Unix(1, 0)),
	)
	reader := &fakeYearlyReader{numbers: map[string]YearlySiteNumbers{"s-a": {Visitors: 9, Pageviews: 1}, "s-b": {Visitors: 9, Pageviews: 1}}}
	j, _ := newYearlyJob(store, reader, time.Date(2027, 1, 1, 8, 30, 0, 0, time.UTC))
	if err := j.RunOnce(context.Background()); err != nil || len(store.produced) != 1 {
		t.Fatalf("%v %d", err, len(store.produced))
	}
	if s := store.produced[0].payload.Sites; s[0].Domain != "a.example" || s[1].Domain != "b.example" {
		t.Errorf("ties by domain: %+v", s)
	}
}

func TestYearlySummaryTopThreeLimits(t *testing.T) {
	store := newFakeYearlyStore(monthlySite("only", orgA, "only.example", "UTC", time.Unix(0, 0)))
	reader := &fakeYearlyReader{numbers: map[string]YearlySiteNumbers{"only": {Visitors: 50, Pageviews: 80,
		TopPages:   []string{"/1", "/2", "/3", "/4", "/5"},
		TopSources: []YearlySource{{"Google", 9}, {"Direct", 8}, {"Bing", 7}, {"Newsletter", 6}, {"Twitter", 6}, {"x.com", 4}, {"Unknown", 99}, {"", 98}}}}}
	j, _ := newYearlyJob(store, reader, time.Date(2027, 1, 1, 8, 30, 0, 0, time.UTC))
	if err := j.RunOnce(context.Background()); err != nil || len(store.produced) != 1 {
		t.Fatalf("%v %d", err, len(store.produced))
	}
	site := store.produced[0].payload.Sites[0]
	if !reflect.DeepEqual(site.TopPages, []string{"/1", "/2", "/3"}) {
		t.Errorf("three pages: %v", site.TopPages)
	}
	var labels []string
	for _, s := range site.TopSources {
		labels = append(labels, fmt.Sprintf("%s=%d", s.Label, s.Visitors))
	}
	if want := []string{"X=10", "Google=9", "Direct=8"}; !reflect.DeepEqual(labels, want) {
		t.Errorf("three sources, merged by name: %v, want %v", labels, want)
	}
}

func TestYearlySummaryOneSiteLinksItsYear(t *testing.T) {
	store := newFakeYearlyStore(monthlySite("only", orgA, "only.example", "UTC", time.Unix(0, 0)))
	j, _ := newYearlyJob(store, &fakeYearlyReader{numbers: map[string]YearlySiteNumbers{"only": {Visitors: 1, Pageviews: 1}}}, time.Date(2027, 1, 1, 8, 30, 0, 0, time.UTC))
	if err := j.RunOnce(context.Background()); err != nil || len(store.produced) != 1 {
		t.Fatalf("%v %d", err, len(store.produced))
	}
	p := store.produced[0].payload
	if p.DashboardURL != p.Sites[0].URL || !strings.Contains(p.DashboardURL, "/sites/only?") {
		t.Errorf("one site: the button opens its year: %q", p.DashboardURL)
	}
	if p.Sites[0].TopPages == nil || p.Sites[0].TopSources == nil {
		t.Errorf("empty lists must marshal as [], never null")
	}
}

func TestYearlySummaryBatchesTheWorkspacesOfOnePass(t *testing.T) {
	var sites []*database.Site
	numbers := map[string]YearlySiteNumbers{}
	flagsFor := []string{}
	for i := 0; i < yearlySummaryBatch+2; i++ {
		id, org := fmt.Sprintf("site-%02d", i), fmt.Sprintf("00000000-0000-4000-8000-%012d", i)
		sites = append(sites, monthlySite(id, org, id+".example", "UTC", time.Unix(0, 0)))
		numbers[id] = YearlySiteNumbers{Visitors: 1, Pageviews: 1}
		flagsFor = append(flagsFor, org)
	}
	store := newFakeYearlyStore(sites...)
	j, flags := newYearlyJob(store, &fakeYearlyReader{numbers: numbers}, time.Date(2027, 1, 1, 8, 30, 0, 0, time.UTC))
	flags.SetFor(features.YearlySummary, flagsFor...)
	for pass, want := range []int{yearlySummaryBatch, 2, 0} {
		before := len(store.produced)
		if err := j.RunOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := len(store.produced) - before; got != want {
			t.Errorf("pass %d produced %d, want %d", pass+1, got, want)
		}
	}
}

func TestYearlySummaryTickHonoursTheKillSwitches(t *testing.T) {
	for _, sw := range []string{features.YearlySummaryDisabled, features.CustomerEmailDisabled} {
		store, reader := twoSiteYearlyWorkspace()
		j, flags := newYearlyJob(store, reader, yearFirstSlot)
		flags.Set(sw, true)
		j.tick(context.Background())
		if len(store.produced) != 0 || len(reader.years) != 0 || len(store.rows) != 0 {
			t.Errorf("%s engaged: nothing read, claimed or sent", sw)
		}
	}
	// The monthly's switch is not the yearly's.
	store, reader := twoSiteYearlyWorkspace()
	j, flags := newYearlyJob(store, reader, yearFirstSlot)
	flags.Set(features.MonthlySummaryDisabled, true)
	j.tick(context.Background())
	if len(store.produced) != 1 {
		t.Errorf("the monthly summary's kill switch must not stop the yearly: %d events", len(store.produced))
	}

	store, reader = twoSiteYearlyWorkspace()
	j, flags = newYearlyJob(store, reader, yearFirstSlot)
	flags.SetReady(false)
	j.tick(context.Background())
	if len(store.produced) != 0 {
		t.Errorf("before the rules load nothing is sent")
	}
	flags.SetReady(true)
	j.tick(context.Background())
	if len(store.produced) != 1 {
		t.Errorf("with the switches clear the tick sends: %d", len(store.produced))
	}
}

func TestStartYearlySummaryNeedsItsFlags(t *testing.T) {
	defer func() {
		if r := recover(); r == nil || !strings.Contains(fmt.Sprint(r), features.YearlySummaryDisabled) {
			t.Errorf("a job that sends and cannot be stopped must not start: recovered %v", r)
		}
	}()
	StartYearlySummary(context.Background(), NewYearlySummaryJob(nil, nil, nil, YearlySummaryConfig{}, time.Now), nil)
}

// TestYearlyAndMonthlySummariesBothGoOnTheFirstOfJanuary: December's monthly summary and the yearly one go the same
// morning, each by its own rules and with its own key.
func TestYearlyAndMonthlySummariesBothGoOnTheFirstOfJanuary(t *testing.T) {
	sites := func() []*database.Site {
		return []*database.Site{monthlySite("site-1", orgA, "one.example", "Europe/Brussels", time.Unix(0, 0))}
	}
	yStore := newFakeYearlyStore(sites()...)
	y, _ := newYearlyJob(yStore, &fakeYearlyReader{numbers: map[string]YearlySiteNumbers{"site-1": {Visitors: 3, Pageviews: 4}}}, yearFirstSlot)
	if err := y.RunOnce(context.Background()); err != nil || len(yStore.produced) != 1 {
		t.Fatalf("yearly: %v, %d events", err, len(yStore.produced))
	}
	mStore := newFakeMonthlyStore(sites()...)
	m, _ := newMonthlyJob(mStore, &fakeMonthlyReader{numbers: map[string]MonthlySiteNumbers{"site-1": {Visitors: 3, Pageviews: 4}}}, yearFirstSlot)
	if err := m.RunOnce(context.Background()); err != nil || len(mStore.produced) != 1 {
		t.Fatalf("monthly: %v, %d events", err, len(mStore.produced))
	}
	if yStore.produced[0].opts.DedupKey != "summary_yearly:"+orgA+":2026" || mStore.produced[0].opts.DedupKey != "summary_monthly:"+orgA+":2026-12" {
		t.Errorf("keys %q and %q", yStore.produced[0].opts.DedupKey, mStore.produced[0].opts.DedupKey)
	}
}

func TestYearlySourcesFor(t *testing.T) {
	got := YearlySourcesFor([]YearlySource{{"Google", 30}, {"Direct", 12}, {"DuckDuckGo", 9}, {"duckduckgo.com", 8}, {"Unknown", 50}, {"", 40}})
	want := []notifications.SummaryYearlySource{
		{Label: "Google", Kind: "favicon", Domain: "google.com", Visitors: 30},
		{Label: "DuckDuckGo", Kind: "favicon", Domain: "duckduckgo.com", Visitors: 17},
		{Label: "Direct", Kind: "direct", Visitors: 12},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("merged by name, then the top three:\n got %+v\nwant %+v", got, want)
	}
	if got := YearlySourcesFor(nil); got == nil || len(got) != 0 {
		t.Errorf("no rows is an empty list, never nil: %#v", got)
	}
}

// ── the operator's preview and test send ──

func TestYearlySummaryPreview(t *testing.T) {
	store, reader := twoSiteYearlyWorkspace()
	j, flags := newYearlyJob(store, reader, time.Date(2027, 3, 15, 15, 0, 0, 0, time.UTC)) // a preview ignores the floor and the window
	pv, err := j.Preview(context.Background(), orgA, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if pv.Year != "2026-01-01" || pv.Slot != "2027-01-01T08:00:00+01:00" || pv.Due != "2027-01-01T08:00:00+01:00" || pv.Sites != 2 || !pv.BetaOn || pv.DecemberOnly {
		t.Errorf("the default year is the last whole year: %+v", pv)
	}
	if pv.Payload == nil || pv.Payload.YearStart != "2026-01-01" || pv.Payload.YearEnd != "2026-12-31" || len(pv.Payload.Sites) != 2 {
		t.Errorf("payload %+v", pv.Payload)
	}
	if len(store.rows) != 0 || len(store.produced) != 0 {
		t.Errorf("a preview claims and sends nothing: %v, %d events", store.rows, len(store.produced))
	}
	flags.SetFor(features.YearlySummary)
	if pv, _ = j.Preview(context.Background(), orgA, time.Time{}); pv.BetaOn {
		t.Errorf("the beta is reported, not asked of the preview")
	}

	pv, err = j.Preview(context.Background(), orgA, time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC))
	if err != nil || pv.Year != "2025-01-01" || pv.Slot != "2026-01-01T08:00:00+01:00" || pv.Payload == nil || pv.Payload.YearEnd != "2025-12-31" {
		t.Errorf("2025: %+v %v", pv, err)
	}
	if _, err := j.Preview(context.Background(), orgB, time.Time{}); !errors.Is(err, ErrYearlySummaryNoSites) {
		t.Errorf("a workspace with no site has nothing to preview: %v", err)
	}
	reader.numbers = map[string]YearlySiteNumbers{}
	if pv, err = j.Preview(context.Background(), orgA, time.Time{}); err != nil || pv.Payload != nil || pv.DecemberOnly {
		t.Errorf("a quiet year previews as null: %+v %v", pv, err)
	}
	reader.numbers = map[string]YearlySiteNumbers{"site-old": {Visitors: 4, Pageviews: 4, AllVisitsInDecember: true}}
	if pv, err = j.Preview(context.Background(), orgA, time.Time{}); err != nil || pv.Payload != nil || !pv.DecemberOnly {
		t.Errorf("a december_only year previews as null and says so: %+v %v", pv, err)
	}
}

func TestYearlySummarySendTest(t *testing.T) {
	const member, outsider = "33333333-3333-4333-8333-333333333333", "44444444-4444-4444-8444-444444444444"
	store, reader := twoSiteYearlyWorkspace()
	store.members[orgA] = []string{member}
	j, flags := newYearlyJob(store, reader, time.Date(2026, 11, 15, 15, 0, 0, 0, time.UTC)) // a test ignores the floor
	flags.SetFor(features.YearlySummary)                                                    // and the beta

	if _, err := j.SendTest(context.Background(), orgA, outsider, time.Time{}); !errors.Is(err, ErrYearlySummaryNotMember) || len(store.produced) != 0 {
		t.Fatalf("a non-member never receives a workspace's numbers: %v", err)
	}
	pv, err := j.SendTest(context.Background(), orgA, member, time.Time{})
	if err != nil || len(store.produced) != 1 {
		t.Fatalf("%v %d", err, len(store.produced))
	}
	p := store.produced[0]
	if pv.Year != "2025-01-01" || p.payload.YearStart != "2025-01-01" || p.typ != notifications.SummaryYearly {
		t.Errorf("the default year is the last whole year: %s", pv.Year)
	}
	if len(p.opts.Recipients) != 1 || p.opts.Recipients[0].SubjectRef != member || !strings.HasPrefix(p.opts.DedupKey, "summary_yearly:test:"+orgA+":2025:"+member+":") {
		t.Errorf("one named recipient and a test key that never stands in for the year: %+v", p.opts)
	}
	if p.opts.DedupKey == summaryYearlyDedupKey(orgA, time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("a test must not use the year's own key")
	}
	if err := notifications.ValidatePayload(notifications.SummaryYearly, p.raw); err != nil {
		t.Error(err)
	}
	if len(store.rows) != 0 {
		t.Errorf("a test claims and records nothing: %v", store.rows)
	}

	reader.numbers = map[string]YearlySiteNumbers{"site-old": {Visitors: 4, Pageviews: 4, AllVisitsInDecember: true}}
	if _, err := j.SendTest(context.Background(), orgA, member, time.Time{}); !errors.Is(err, ErrYearlySummaryDecemberOnly) {
		t.Errorf("a december_only year sends nothing, a test included: %v", err)
	}
	reader.numbers = map[string]YearlySiteNumbers{}
	if _, err := j.SendTest(context.Background(), orgA, member, time.Time{}); !errors.Is(err, ErrYearlySummaryQuiet) {
		t.Errorf("a quiet year has nothing to send: %v", err)
	}
	flags.Set(features.YearlySummaryDisabled, true)
	if _, err := j.SendTest(context.Background(), orgA, member, time.Time{}); !errors.Is(err, ErrYearlySummaryHeld) {
		t.Errorf("the kill switch holds a test too: %v", err)
	}
	if _, err := j.SendTest(context.Background(), orgB, member, time.Time{}); err == nil {
		t.Errorf("a workspace with no site has nothing to send")
	}
}
