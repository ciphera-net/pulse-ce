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

// The monthly summary's tests follow the weekly's (weekly_summary_job_test.go, whose helpers they share: the two
// workspace ids, weeklySite, mustLoc), with the calendar month in place of the week.

// ── fakes ──

type monthlyProduce struct {
	org     string
	typ     notifications.NotificationType
	payload notifications.SummaryMonthlyPayload
	raw     json.RawMessage
	link    string
	opts    messaging.ProduceOpts
}

type fakeMonthlyStore struct {
	mu         sync.Mutex
	sites      []*database.Site
	rows       map[string]database.MonthlySummaryRow
	finished   map[string]string // org|month → status
	sitesSent  map[string]int
	members    map[string][]string
	listedFrom []time.Time // the look-back of every ListMonthlySummaries
	produced   []monthlyProduce
	produceErr error
}

func newFakeMonthlyStore(sites ...*database.Site) *fakeMonthlyStore {
	return &fakeMonthlyStore{sites: sites, rows: map[string]database.MonthlySummaryRow{}, finished: map[string]string{},
		sitesSent: map[string]int{}, members: map[string][]string{}}
}

func (f *fakeMonthlyStore) ListWeeklySummarySites(context.Context) ([]*database.Site, error) {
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

func (f *fakeMonthlyStore) ListMonthlySummaries(_ context.Context, from time.Time) ([]database.MonthlySummaryRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listedFrom = append(f.listedFrom, from)
	var out []database.MonthlySummaryRow
	for _, r := range f.rows {
		if !r.MonthStart.Before(time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, time.UTC)) {
			out = append(out, r)
		}
	}
	return out, nil
}

// ClaimMonthlySummary mirrors the SQL: insert, or take over a claimed row whose claim is older than staleBefore.
func (f *fakeMonthlyStore) ClaimMonthlySummary(_ context.Context, orgID string, month, now, staleBefore time.Time) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	k := monthlyKey(orgID, month)
	if r, ok := f.rows[k]; ok {
		if r.Status != database.MonthlySummaryClaimed || !r.ClaimedAt.Before(staleBefore) {
			return false, nil
		}
	}
	f.rows[k] = database.MonthlySummaryRow{OrganizationID: orgID, MonthStart: month, Status: database.MonthlySummaryClaimed, ClaimedAt: now}
	return true, nil
}

func (f *fakeMonthlyStore) FinishMonthlySummary(_ context.Context, orgID string, month time.Time, status string, sites int, _ time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	k := monthlyKey(orgID, month)
	r, ok := f.rows[k]
	if !ok || r.Status != database.MonthlySummaryClaimed {
		return nil
	}
	r.Status = status
	f.rows[k] = r
	f.finished[k] = status
	f.sitesSent[k] = sites
	return nil
}

func (f *fakeMonthlyStore) CurrentOrgMembers(_ context.Context, orgID string, userIDs []string) ([]string, error) {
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

func (f *fakeMonthlyStore) CreateAndFanoutEvent(_ context.Context, org string, typ notifications.NotificationType, payload json.RawMessage, link, _ *string, opts messaging.ProduceOpts) (string, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.produceErr != nil {
		return "", 0, f.produceErr
	}
	var p notifications.SummaryMonthlyPayload
	if err := json.Unmarshal(payload, &p); err != nil {
		return "", 0, err
	}
	f.produced = append(f.produced, monthlyProduce{org: org, typ: typ, payload: p, raw: payload, link: *link, opts: opts})
	return "evt", 1, nil
}

type fakeMonthlyReader struct {
	numbers map[string]MonthlySiteNumbers
	err     error
	months  []time.Time
}

func (r *fakeMonthlyReader) MonthlySiteNumbers(_ context.Context, site *database.Site, month time.Time) (MonthlySiteNumbers, error) {
	r.months = append(r.months, month)
	if r.err != nil {
		return MonthlySiteNumbers{}, r.err
	}
	return r.numbers[site.ID], nil
}

func monthlySite(id, org, domain, tz string, created time.Time) *database.Site {
	return weeklySite(id, org, domain, tz, created)
}

// monthlyFloor is the floor of every test below that does not name its own.
var monthlyFloor = time.Date(2026, 11, 9, 0, 0, 0, 0, time.UTC)

// newMonthlyJob returns a job with fake feature flags, which carry only its kill switches.
func newMonthlyJob(store *fakeMonthlyStore, reader *fakeMonthlyReader, now time.Time) (*MonthlySummaryJob, *featurestest.Fake) {
	j := NewMonthlySummaryJob(store, reader, nil, MonthlySummaryConfig{NotBefore: monthlyFloor, FrontendURL: "https://pulse.example/"}, func() time.Time { return now })
	flags := featurestest.New()
	j.SetFlags(flags)
	return j, flags
}

// The first slot after the floor: the 1st of December 2026, 08:00 in Brussels (CET, 07:00 UTC), summarising November.
var (
	decemberFirstSlot = time.Date(2026, 12, 1, 7, 30, 0, 0, time.UTC) // 08:30 in Brussels
	novemberMonth     = time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
)

// ── the schedule ──

func TestMonthlySlot(t *testing.T) {
	brussels := mustLoc(t, "Europe/Brussels")
	la := mustLoc(t, "America/Los_Angeles")
	tokyo := mustLoc(t, "Asia/Tokyo")
	for _, tc := range []struct {
		now        time.Time
		loc        *time.Location
		slot, from string
	}{
		// 1 December 2026, 08:00 in Brussels is 07:00 UTC (CET).
		{time.Date(2026, 12, 1, 7, 0, 0, 0, time.UTC), brussels, "2026-12-01T08:00:00+01:00", "2026-11-01"},
		{time.Date(2026, 12, 1, 6, 59, 59, 0, time.UTC), brussels, "2026-11-01T08:00:00+01:00", "2026-10-01"},
		{time.Date(2026, 12, 17, 15, 0, 0, 0, time.UTC), brussels, "2026-12-01T08:00:00+01:00", "2026-11-01"},
		{time.Date(2026, 12, 31, 22, 59, 0, 0, time.UTC), brussels, "2026-12-01T08:00:00+01:00", "2026-11-01"}, // 31 December, 23:59 local
		// The year boundary: the January slot summarises December, and the minute before it is still December's slot.
		{time.Date(2027, 1, 1, 7, 0, 0, 0, time.UTC), brussels, "2027-01-01T08:00:00+01:00", "2026-12-01"},
		{time.Date(2027, 1, 1, 6, 59, 0, 0, time.UTC), brussels, "2026-12-01T08:00:00+01:00", "2026-11-01"},
		// Los Angeles: 08:00 PST is 16:00 UTC. 1 November 2026 is the day it leaves summer time (02:00 PDT back to
		// 01:00 PST), so that day's slot is PST and the one before it PDT.
		{time.Date(2026, 11, 1, 15, 59, 0, 0, time.UTC), la, "2026-10-01T08:00:00-07:00", "2026-09-01"},
		{time.Date(2026, 11, 1, 16, 0, 0, 0, time.UTC), la, "2026-11-01T08:00:00-08:00", "2026-10-01"},
		// Tokyo's 1 December 08:00 is 30 November 23:00 UTC.
		{time.Date(2026, 11, 30, 22, 59, 0, 0, time.UTC), tokyo, "2026-11-01T08:00:00+09:00", "2026-10-01"},
		{time.Date(2026, 11, 30, 23, 0, 0, 0, time.UTC), tokyo, "2026-12-01T08:00:00+09:00", "2026-11-01"},
		// Brussels left summer time on 25 October 2026: the slot stays at 08:00 local on either side of it.
		{time.Date(2026, 10, 1, 6, 0, 0, 0, time.UTC), brussels, "2026-10-01T08:00:00+02:00", "2026-09-01"},
		{time.Date(2026, 10, 1, 5, 59, 0, 0, time.UTC), brussels, "2026-09-01T08:00:00+02:00", "2026-08-01"},
		{time.Date(2026, 11, 1, 7, 0, 0, 0, time.UTC), brussels, "2026-11-01T08:00:00+01:00", "2026-10-01"},
		// ... and entered it on 29 March 2026.
		{time.Date(2026, 4, 1, 6, 0, 0, 0, time.UTC), brussels, "2026-04-01T08:00:00+02:00", "2026-03-01"},
		{time.Date(2026, 4, 1, 5, 59, 0, 0, time.UTC), brussels, "2026-03-01T08:00:00+01:00", "2026-02-01"},
		// A short month: March's slot summarises a 28-day February.
		{time.Date(2027, 3, 1, 7, 0, 0, 0, time.UTC), brussels, "2027-03-01T08:00:00+01:00", "2027-02-01"},
	} {
		slot, month := MonthlySlot(tc.now, tc.loc)
		if got := slot.Format(time.RFC3339); got != tc.slot {
			t.Errorf("now %s in %s: slot %s, want %s", tc.now.Format(time.RFC3339), tc.loc, got, tc.slot)
		}
		if got := month.Format("2006-01-02"); got != tc.from || month.Location() != time.UTC || month.Day() != 1 {
			t.Errorf("now %s in %s: month %s (%s), want %s", tc.now.Format(time.RFC3339), tc.loc, got, month.Location(), tc.from)
		}
	}
}

// TestMonthlyDueWaitsForEverySitesMonth: a site west of the oldest one finishes its month later, and the email waits
// for it, so no number in it covers a partial month; a site east of it finishes earlier and never delays anything.
func TestMonthlyDueWaitsForEverySitesMonth(t *testing.T) {
	brussels := mustLoc(t, "Europe/Brussels")
	slot, month := MonthlySlot(decemberFirstSlot, brussels)
	sites := []*database.Site{
		monthlySite("s1", orgA, "a.example", "Europe/Brussels", time.Unix(0, 0)),
		monthlySite("s2", orgA, "b.example", "America/Los_Angeles", time.Unix(1, 0)),
		monthlySite("s3", orgA, "c.example", "Asia/Tokyo", time.Unix(2, 0)),
	}
	if got := monthlyDue(slot, month, sites).UTC(); !got.Equal(time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)) {
		t.Errorf("due %s, want Los Angeles' 1 December 00:00 (08:00 UTC)", got)
	}
	if got := monthlyDue(slot, month, []*database.Site{sites[0], sites[2]}).UTC(); !got.Equal(time.Date(2026, 12, 1, 7, 0, 0, 0, time.UTC)) {
		t.Errorf("Brussels and Tokyo: due %s, want the slot (07:00 UTC)", got)
	}

	// 1 November 2026: Los Angeles' October ends at 00:00 PDT, 07:00 UTC, the same instant as Brussels' slot (08:00 CET).
	slot, month = MonthlySlot(time.Date(2026, 11, 1, 7, 30, 0, 0, time.UTC), brussels)
	if got := monthlyDue(slot, month, sites).UTC(); !got.Equal(time.Date(2026, 11, 1, 7, 0, 0, 0, time.UTC)) {
		t.Errorf("1 November: due %s, want 07:00 UTC", got)
	}
}

// TestMonthlyDedupKey: the exactly-once key names the workspace and the month, in year-month form, and nothing else.
func TestMonthlyDedupKey(t *testing.T) {
	for _, tc := range []struct {
		month time.Time
		want  string
	}{
		{time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC), "summary_monthly:" + orgA + ":2026-11"},
		{time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), "summary_monthly:" + orgA + ":2026-12"},
		{time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), "summary_monthly:" + orgA + ":2027-01"},
	} {
		if got := summaryMonthlyDedupKey(orgA, tc.month); got != tc.want {
			t.Errorf("dedup key %q, want %q", got, tc.want)
		}
	}
}

// ── the pass ──

func twoSiteMonthlyWorkspace() (*fakeMonthlyStore, *fakeMonthlyReader) {
	store := newFakeMonthlyStore(
		monthlySite("site-old", orgA, "old.example", "Europe/Brussels", time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)),
		monthlySite("site-new", orgA, "new.example", "Europe/Brussels", time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)),
	)
	reader := &fakeMonthlyReader{numbers: map[string]MonthlySiteNumbers{
		"site-old": {Visitors: 40, VisitorsPrevious: 50, Pageviews: 90, PageviewsPrevious: 80,
			TopPages: []string{"/", "/a", "/b", "/c"}, TopSources: []MonthlySource{{"Google", 20}, {"Direct", 10}, {"news.ycombinator.com", 5}, {"Bing", 1}}},
		"site-new": {Visitors: 300, VisitorsPrevious: 0, Pageviews: 700, PageviewsPrevious: 0,
			TopPages: []string{"/"}, TopSources: []MonthlySource{{"Shared Link", 2}}},
	}}
	return store, reader
}

func TestMonthlySummarySendsOnceAfterTheSlot(t *testing.T) {
	store, reader := twoSiteMonthlyWorkspace()
	j, _ := newMonthlyJob(store, reader, decemberFirstSlot)
	if err := j.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(store.produced) != 1 {
		t.Fatalf("produced %d events, want 1", len(store.produced))
	}
	p := store.produced[0]
	if p.org != orgA || p.typ != notifications.SummaryMonthly {
		t.Errorf("event %s %s", p.org, p.typ)
	}
	if p.opts.DedupKey != "summary_monthly:"+orgA+":2026-11" || len(p.opts.Recipients) != 0 {
		t.Errorf("one fan-out event keyed by workspace and month: %+v", p.opts)
	}
	if err := notifications.ValidatePayload(notifications.SummaryMonthly, p.raw); err != nil {
		t.Errorf("the payload must pass the chokepoint's schema: %v", err)
	}
	pl := p.payload
	if pl.MonthStart != "2026-11-01" || pl.MonthEnd != "2026-11-30" || pl.MoreSites != 0 || pl.DashboardURL != "https://pulse.example/sites" || p.link != pl.DashboardURL {
		t.Errorf("payload head: %+v link %q", pl, p.link)
	}
	if len(pl.Sites) != 2 || pl.Sites[0].Domain != "new.example" || pl.Sites[1].Domain != "old.example" {
		t.Fatalf("sites must be ordered by visitors: %+v", pl.Sites)
	}
	old := pl.Sites[1]
	if old.URL != "https://pulse.example/sites/site-old?end=2026-11-30&period=custom&start=2026-11-01" {
		t.Errorf("site url %q", old.URL)
	}
	if !reflect.DeepEqual(old.TopPages, []string{"/", "/a", "/b"}) {
		t.Errorf("top pages capped at three: %v", old.TopPages)
	}
	wantSources := []notifications.SummaryMonthlySource{
		{Label: "Google", Kind: "favicon", Domain: "google.com", Visitors: 20},
		{Label: "Direct", Kind: "direct", Domain: "", Visitors: 10},
		{Label: "Hacker News", Kind: "favicon", Domain: "news.ycombinator.com", Visitors: 5},
	}
	if !reflect.DeepEqual(old.TopSources, wantSources) {
		t.Errorf("sources %+v", old.TopSources)
	}
	if old.Visitors != 40 || old.VisitorsPrevious != 50 || old.Pageviews != 90 || old.PageviewsPrevious != 80 {
		t.Errorf("counts as measured: %+v", old)
	}
	for _, m := range reader.months {
		if m.Format("2006-01-02") != "2026-11-01" {
			t.Errorf("read month %s", m)
		}
	}
	if store.finished[monthlyKey(orgA, novemberMonth)] != database.MonthlySummarySent || store.sitesSent[monthlyKey(orgA, novemberMonth)] != 2 {
		t.Errorf("the month must be recorded sent with its two sites: %v %v", store.finished, store.sitesSent)
	}
	// The next pass reads nothing and sends nothing.
	reads := len(reader.months)
	if err := j.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(store.produced) != 1 || len(reader.months) != reads {
		t.Errorf("a finished month is never read or sent again: %d events, %d reads", len(store.produced), len(reader.months))
	}
}

// TestMonthlySummaryRecordedLookBackReachesTheJudgedMonth: the pass lists recorded months from at least 45 days back,
// and far enough to reach the first day of the month it judges at the last minute before the next slot (about 61 days
// in this case, 63 at most), where a claim the window closed on is still recorded missed.
func TestMonthlySummaryRecordedLookBackReachesTheJudgedMonth(t *testing.T) {
	store, reader := twoSiteMonthlyWorkspace()
	now := decemberFirstSlot
	j, _ := newMonthlyJob(store, reader, now)
	if err := j.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(store.listedFrom) != 1 || now.Sub(store.listedFrom[0]) < 45*24*time.Hour {
		t.Fatalf("the look-back %v from %v must reach at least 45 days", store.listedFrom, now)
	}

	// 06:59 UTC on 1 December is the last minute of 1 November's slot, whose month is October (61 days back).
	october := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	store, reader = twoSiteMonthlyWorkspace()
	store.rows[monthlyKey(orgA, october)] = database.MonthlySummaryRow{OrganizationID: orgA, MonthStart: october, Status: database.MonthlySummaryClaimed,
		ClaimedAt: time.Date(2026, 11, 1, 7, 10, 0, 0, time.UTC)}
	j, _ = newMonthlyJob(store, reader, time.Date(2026, 12, 1, 6, 59, 0, 0, time.UTC))
	j.cfg.NotBefore = october // November's slot is before the tests' usual floor
	if err := j.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if store.finished[monthlyKey(orgA, october)] != database.MonthlySummaryMissed || len(store.produced) != 0 {
		t.Errorf("a month claimed and never finished is recorded missed for as long as it is the judged one: %v, %d events", store.finished, len(store.produced))
	}
}

// TestMonthlySummaryYearBoundary: on 1 January the month summarised is December of the year before, and its key, its
// first and last day and its links all say so.
func TestMonthlySummaryYearBoundary(t *testing.T) {
	store, reader := twoSiteMonthlyWorkspace()
	j, _ := newMonthlyJob(store, reader, time.Date(2027, 1, 1, 7, 30, 0, 0, time.UTC))
	if err := j.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(store.produced) != 1 {
		t.Fatalf("produced %d events, want 1", len(store.produced))
	}
	p := store.produced[0]
	if p.opts.DedupKey != "summary_monthly:"+orgA+":2026-12" {
		t.Errorf("dedup key %q", p.opts.DedupKey)
	}
	if p.payload.MonthStart != "2026-12-01" || p.payload.MonthEnd != "2026-12-31" {
		t.Errorf("month %s to %s", p.payload.MonthStart, p.payload.MonthEnd)
	}
	if got := p.payload.Sites[1].URL; got != "https://pulse.example/sites/site-old?end=2026-12-31&period=custom&start=2026-12-01" {
		t.Errorf("site url %q", got)
	}
	if err := notifications.ValidatePayload(notifications.SummaryMonthly, p.raw); err != nil {
		t.Error(err)
	}
	for _, m := range reader.months {
		if m.Format("2006-01-02") != "2026-12-01" {
			t.Errorf("read month %s", m)
		}
	}
}

// TestMonthlySummaryMonthLengths: the last day is the month's own, in a 28-day February, a leap one and a 31-day month.
func TestMonthlySummaryMonthLengths(t *testing.T) {
	for _, tc := range []struct {
		now        time.Time
		start, end string
	}{
		{time.Date(2027, 3, 1, 7, 30, 0, 0, time.UTC), "2027-02-01", "2027-02-28"},
		{time.Date(2028, 3, 1, 7, 30, 0, 0, time.UTC), "2028-02-01", "2028-02-29"},
		{time.Date(2027, 2, 1, 7, 30, 0, 0, time.UTC), "2027-01-01", "2027-01-31"},
		{time.Date(2027, 5, 1, 6, 30, 0, 0, time.UTC), "2027-04-01", "2027-04-30"}, // Brussels is on summer time: 08:30 local
	} {
		store, reader := twoSiteMonthlyWorkspace()
		j, _ := newMonthlyJob(store, reader, tc.now)
		if err := j.RunOnce(context.Background()); err != nil || len(store.produced) != 1 {
			t.Fatalf("%s: %v, %d events", tc.now.Format("2006-01-02"), err, len(store.produced))
		}
		if p := store.produced[0].payload; p.MonthStart != tc.start || p.MonthEnd != tc.end {
			t.Errorf("%s: month %s to %s, want %s to %s", tc.now.Format("2006-01-02"), p.MonthStart, p.MonthEnd, tc.start, tc.end)
		}
	}
}

// TestMonthlySummaryPayloadKeysMatchIrisSchema pins the wire keys to iris pulse.summary_monthly.v1, whose objects are
// closed: a renamed or added key here is a 422 there.
func TestMonthlySummaryPayloadKeysMatchIrisSchema(t *testing.T) {
	store, reader := twoSiteMonthlyWorkspace()
	j, _ := newMonthlyJob(store, reader, decemberFirstSlot)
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
	if got := keys(top); !reflect.DeepEqual(got, []string{"dashboard_url", "month_end", "month_start", "more_sites", "sites"}) {
		t.Errorf("top-level keys %v", got)
	}
	site := top["sites"].([]any)[1].(map[string]any)
	if got := keys(site); !reflect.DeepEqual(got, []string{"domain", "pageviews", "pageviews_previous", "site_id", "top_pages", "top_sources", "url", "visitors", "visitors_previous"}) {
		t.Errorf("site keys %v", got)
	}
	src := site["top_sources"].([]any)[0].(map[string]any)
	if got := keys(src); !reflect.DeepEqual(got, []string{"domain", "kind", "label", "visitors"}) {
		t.Errorf("source keys %v", got)
	}
}

func TestMonthlySummaryGates(t *testing.T) {
	for _, tc := range []struct {
		name  string
		now   time.Time
		setup func(*MonthlySummaryJob, *featurestest.Fake, *fakeMonthlyStore)
	}{
		{"before the slot", time.Date(2026, 12, 1, 6, 59, 0, 0, time.UTC), nil},
		{"slot before the floor", time.Date(2026, 11, 1, 7, 30, 0, 0, time.UTC), nil},
		{"past the window, never claimed", time.Date(2026, 12, 2, 7, 30, 0, 0, time.UTC), nil},
		{"finished month", decemberFirstSlot, func(_ *MonthlySummaryJob, _ *featurestest.Fake, s *fakeMonthlyStore) {
			s.rows[monthlyKey(orgA, novemberMonth)] = database.MonthlySummaryRow{OrganizationID: orgA, MonthStart: novemberMonth, Status: database.MonthlySummaryQuiet, ClaimedAt: time.Date(2026, 12, 1, 7, 0, 0, 0, time.UTC)}
		}},
		{"claimed by the other replica 10 minutes ago", decemberFirstSlot, func(_ *MonthlySummaryJob, _ *featurestest.Fake, s *fakeMonthlyStore) {
			s.rows[monthlyKey(orgA, novemberMonth)] = database.MonthlySummaryRow{OrganizationID: orgA, MonthStart: novemberMonth, Status: database.MonthlySummaryClaimed, ClaimedAt: time.Date(2026, 12, 1, 7, 20, 0, 0, time.UTC)}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store, reader := twoSiteMonthlyWorkspace()
			j, flags := newMonthlyJob(store, reader, tc.now)
			var seeded int
			if tc.setup != nil {
				tc.setup(j, flags, store)
				seeded = len(store.rows)
			}
			if err := j.RunOnce(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(store.produced) != 0 || len(reader.months) != 0 {
				t.Errorf("nothing may be read or sent: %d events, %d reads", len(store.produced), len(reader.months))
			}
			if len(store.rows) != seeded {
				t.Errorf("nothing may be claimed: %d rows, %d seeded", len(store.rows), seeded)
			}
			if tc.name == "past the window, never claimed" && len(store.finished) != 0 {
				t.Errorf("a month nobody claimed is not recorded missed: %v", store.finished)
			}
		})
	}
}

// TestMonthlySummaryGoesToEveryWorkspace: no flag decides the audience, so every workspace with a month is sent, once.
func TestMonthlySummaryGoesToEveryWorkspace(t *testing.T) {
	store := newFakeMonthlyStore(
		monthlySite("a-site", orgA, "a.example", "Europe/Brussels", time.Unix(0, 0)),
		monthlySite("b-site", orgB, "b.example", "Europe/Brussels", time.Unix(0, 0)),
	)
	reader := &fakeMonthlyReader{numbers: map[string]MonthlySiteNumbers{"a-site": {Visitors: 5, Pageviews: 9}, "b-site": {Visitors: 7, Pageviews: 11}}}
	j, _ := newMonthlyJob(store, reader, decemberFirstSlot)
	for i := 0; i < 2; i++ {
		if err := j.RunOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	sent := map[string]int{}
	for _, p := range store.produced {
		sent[p.org]++
	}
	if len(store.produced) != 2 || sent[orgA] != 1 || sent[orgB] != 1 {
		t.Errorf("each workspace is sent its month once: %v", sent)
	}
}

func TestMonthlySummaryWaitsForAWesternSite(t *testing.T) {
	store, reader := twoSiteMonthlyWorkspace()
	store.sites[1].Timezone = "America/Los_Angeles" // the newer site: Brussels still sets the slot
	j, _ := newMonthlyJob(store, reader, decemberFirstSlot)
	if err := j.RunOnce(context.Background()); err != nil || len(store.produced) != 0 {
		t.Fatalf("Los Angeles' month has not ended at 07:30 UTC: %v, %d events", err, len(store.produced))
	}
	j.now = func() time.Time { return time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC) }
	if err := j.RunOnce(context.Background()); err != nil || len(store.produced) != 1 {
		t.Fatalf("due at Los Angeles' 1 December 00:00: %v, %d events", err, len(store.produced))
	}
}

func TestMonthlySummaryQuietMonthSendsNothing(t *testing.T) {
	store, reader := twoSiteMonthlyWorkspace()
	reader.numbers = map[string]MonthlySiteNumbers{}
	j, _ := newMonthlyJob(store, reader, decemberFirstSlot)
	if err := j.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(store.produced) != 0 || store.finished[monthlyKey(orgA, novemberMonth)] != database.MonthlySummaryQuiet {
		t.Errorf("a month with no visits sends nothing and is recorded quiet: %d events, %v", len(store.produced), store.finished)
	}
}

func TestMonthlySummaryStaleClaimIsRetriedAndMissedAfterTheWindow(t *testing.T) {
	stale := func(s *fakeMonthlyStore) {
		s.rows[monthlyKey(orgA, novemberMonth)] = database.MonthlySummaryRow{OrganizationID: orgA, MonthStart: novemberMonth, Status: database.MonthlySummaryClaimed, ClaimedAt: time.Date(2026, 12, 1, 7, 0, 0, 0, time.UTC)}
	}
	store, reader := twoSiteMonthlyWorkspace()
	stale(store)
	j, _ := newMonthlyJob(store, reader, time.Date(2026, 12, 1, 7, 45, 0, 0, time.UTC))
	if err := j.RunOnce(context.Background()); err != nil || len(store.produced) != 1 {
		t.Fatalf("a claim 45 minutes old is taken over: %v, %d events", err, len(store.produced))
	}

	store, reader = twoSiteMonthlyWorkspace()
	stale(store)
	j, _ = newMonthlyJob(store, reader, time.Date(2026, 12, 2, 7, 30, 0, 0, time.UTC))
	if err := j.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(store.produced) != 0 || store.finished[monthlyKey(orgA, novemberMonth)] != database.MonthlySummaryMissed {
		t.Errorf("a claimed month the window closed on is recorded missed and never sent late: %d events, %v", len(store.produced), store.finished)
	}

	// The window is 24 hours from the moment the month is due, not from the slot: a western site's later end moves it.
	store, reader = twoSiteMonthlyWorkspace()
	store.sites[1].Timezone = "America/Los_Angeles" // due 08:00 UTC
	j, _ = newMonthlyJob(store, reader, time.Date(2026, 12, 2, 7, 30, 0, 0, time.UTC))
	if err := j.RunOnce(context.Background()); err != nil || len(store.produced) != 1 {
		t.Fatalf("23.5 hours after a western site's month ended is still inside the window: %v, %d events", err, len(store.produced))
	}
}

func TestMonthlySummaryIrisRefusals(t *testing.T) {
	store, reader := twoSiteMonthlyWorkspace()
	store.produceErr = &messaging.APIError{Status: 422, Body: messaging.ErrorBody{Error: messaging.ErrorDetail{Code: "payload_invalid", Terminal: true}}}
	j, _ := newMonthlyJob(store, reader, decemberFirstSlot)
	if err := j.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if store.finished[monthlyKey(orgA, novemberMonth)] != database.MonthlySummaryFailed {
		t.Errorf("a terminal refusal is recorded failed: %v", store.finished)
	}

	store, reader = twoSiteMonthlyWorkspace()
	store.produceErr = errors.New("connection reset")
	j, _ = newMonthlyJob(store, reader, decemberFirstSlot)
	if err := j.RunOnce(context.Background()); err == nil {
		t.Fatal("a failed produce must fail the pass")
	}
	if r := store.rows[monthlyKey(orgA, novemberMonth)]; r.Status != database.MonthlySummaryClaimed || len(store.finished) != 0 {
		t.Errorf("the month stays claimed for the retry: %+v %v", r, store.finished)
	}

	store, reader = twoSiteMonthlyWorkspace()
	reader.err = errors.New("clickhouse unavailable")
	j, _ = newMonthlyJob(store, reader, decemberFirstSlot)
	if err := j.RunOnce(context.Background()); err == nil || len(store.produced) != 0 || len(store.finished) != 0 {
		t.Errorf("a failed read sends nothing and records nothing: %v %d %v", err, len(store.produced), store.finished)
	}
}

func TestMonthlySummaryListsTenSites(t *testing.T) {
	var sites []*database.Site
	numbers := map[string]MonthlySiteNumbers{}
	for i := 0; i < 12; i++ {
		id := fmt.Sprintf("site-%02d", i)
		sites = append(sites, monthlySite(id, orgA, id+".example", "UTC", time.Date(2026, 1, 1+i, 0, 0, 0, 0, time.UTC)))
		numbers[id] = MonthlySiteNumbers{Visitors: int64(100 + i), Pageviews: int64(200 + i)}
	}
	store := newFakeMonthlyStore(sites...)
	j, _ := newMonthlyJob(store, &fakeMonthlyReader{numbers: numbers}, time.Date(2026, 12, 1, 8, 30, 0, 0, time.UTC))
	if err := j.RunOnce(context.Background()); err != nil || len(store.produced) != 1 {
		t.Fatalf("%v %d", err, len(store.produced))
	}
	p := store.produced[0].payload
	if len(p.Sites) != MonthlySummaryMaxSites || p.MoreSites != 2 || p.Sites[0].Domain != "site-11.example" || p.DashboardURL != "https://pulse.example/sites" {
		t.Errorf("ten sites, most visitors first, two more counted: %d %d %s %s", len(p.Sites), p.MoreSites, p.Sites[0].Domain, p.DashboardURL)
	}
	if err := notifications.ValidatePayload(notifications.SummaryMonthly, store.produced[0].raw); err != nil {
		t.Error(err)
	}
}

func TestMonthlySummaryTopThreeLimits(t *testing.T) {
	store := newFakeMonthlyStore(monthlySite("only", orgA, "only.example", "UTC", time.Unix(0, 0)))
	reader := &fakeMonthlyReader{numbers: map[string]MonthlySiteNumbers{"only": {Visitors: 50, Pageviews: 80,
		TopPages:   []string{"/1", "/2", "/3", "/4", "/5"},
		TopSources: []MonthlySource{{"Google", 9}, {"Direct", 8}, {"Bing", 7}, {"Newsletter", 6}, {"Twitter", 6}, {"x.com", 4}, {"Unknown", 99}, {"", 98}}}}}
	j, _ := newMonthlyJob(store, reader, time.Date(2026, 12, 1, 8, 30, 0, 0, time.UTC))
	if err := j.RunOnce(context.Background()); err != nil || len(store.produced) != 1 {
		t.Fatalf("%v %d", err, len(store.produced))
	}
	site := store.produced[0].payload.Sites[0]
	if !reflect.DeepEqual(site.TopPages, []string{"/1", "/2", "/3"}) {
		t.Errorf("three pages: %v", site.TopPages)
	}
	// X is Twitter's new name: the two rows merge (6 + 4 = 10) and rank first, as on the dashboard's card; Unknown and
	// the empty referrer are left out.
	var labels []string
	for _, s := range site.TopSources {
		labels = append(labels, fmt.Sprintf("%s=%d", s.Label, s.Visitors))
	}
	if want := []string{"X=10", "Google=9", "Direct=8"}; !reflect.DeepEqual(labels, want) {
		t.Errorf("three sources, merged by name: %v, want %v", labels, want)
	}
}

func TestMonthlySummaryOneSiteLinksItsMonth(t *testing.T) {
	store := newFakeMonthlyStore(monthlySite("only", orgA, "only.example", "UTC", time.Unix(0, 0)))
	j, _ := newMonthlyJob(store, &fakeMonthlyReader{numbers: map[string]MonthlySiteNumbers{"only": {Visitors: 1, Pageviews: 1}}}, time.Date(2026, 12, 1, 8, 30, 0, 0, time.UTC))
	if err := j.RunOnce(context.Background()); err != nil || len(store.produced) != 1 {
		t.Fatalf("%v %d", err, len(store.produced))
	}
	p := store.produced[0].payload
	if p.DashboardURL != p.Sites[0].URL || !strings.Contains(p.DashboardURL, "/sites/only?") {
		t.Errorf("one site: the button opens its month: %q", p.DashboardURL)
	}
	if p.Sites[0].TopPages == nil || p.Sites[0].TopSources == nil {
		t.Errorf("empty lists must marshal as [], never null")
	}
}

func TestMonthlySummaryBatchesTheWorkspacesOfOnePass(t *testing.T) {
	var sites []*database.Site
	numbers := map[string]MonthlySiteNumbers{}
	for i := 0; i < monthlySummaryBatch+2; i++ {
		id, org := fmt.Sprintf("site-%02d", i), fmt.Sprintf("00000000-0000-4000-8000-%012d", i)
		sites = append(sites, monthlySite(id, org, id+".example", "UTC", time.Unix(0, 0)))
		numbers[id] = MonthlySiteNumbers{Visitors: 1, Pageviews: 1}
	}
	store := newFakeMonthlyStore(sites...)
	j, _ := newMonthlyJob(store, &fakeMonthlyReader{numbers: numbers}, time.Date(2026, 12, 1, 8, 30, 0, 0, time.UTC))
	for pass, want := range []int{monthlySummaryBatch, 2, 0} {
		before := len(store.produced)
		if err := j.RunOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := len(store.produced) - before; got != want {
			t.Errorf("pass %d produced %d, want %d", pass+1, got, want)
		}
	}
}

func TestMonthlySummaryTickHonoursTheKillSwitches(t *testing.T) {
	for _, sw := range []string{features.MonthlySummaryDisabled, features.CustomerEmailDisabled} {
		store, reader := twoSiteMonthlyWorkspace()
		j, flags := newMonthlyJob(store, reader, decemberFirstSlot)
		flags.Set(sw, true)
		j.tick(context.Background())
		if len(store.produced) != 0 || len(reader.months) != 0 || len(store.rows) != 0 {
			t.Errorf("%s engaged: nothing read, claimed or sent", sw)
		}
	}
	// The weekly's switch is not the monthly's.
	store, reader := twoSiteMonthlyWorkspace()
	j, flags := newMonthlyJob(store, reader, decemberFirstSlot)
	flags.Set(features.WeeklySummaryDisabled, true)
	j.tick(context.Background())
	if len(store.produced) != 1 {
		t.Errorf("the weekly summary's kill switch must not stop the monthly: %d events", len(store.produced))
	}

	store, reader = twoSiteMonthlyWorkspace()
	j, flags = newMonthlyJob(store, reader, decemberFirstSlot)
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

func TestStartMonthlySummaryNeedsItsFlags(t *testing.T) {
	defer func() {
		if r := recover(); r == nil || !strings.Contains(fmt.Sprint(r), features.MonthlySummaryDisabled) {
			t.Errorf("a job that sends and cannot be stopped must not start: recovered %v", r)
		}
	}()
	StartMonthlySummary(context.Background(), NewMonthlySummaryJob(nil, nil, nil, MonthlySummaryConfig{}, time.Now), nil)
}

// TestMonthlyAndWeeklySummariesBothGoOnAMondayThatIsTheFirst: 1 February 2027 is a Monday. Each summary goes by its own
// rules, with its own key; nothing in either knows about the other.
func TestMonthlyAndWeeklySummariesBothGoOnAMondayThatIsTheFirst(t *testing.T) {
	now := time.Date(2027, 2, 1, 7, 30, 0, 0, time.UTC) // Monday, 08:30 in Brussels
	if now.Weekday() != time.Monday {
		t.Fatalf("%s is a %s", now.Format("2006-01-02"), now.Weekday())
	}
	sites := func() []*database.Site {
		return []*database.Site{monthlySite("site-1", orgA, "one.example", "Europe/Brussels", time.Unix(0, 0))}
	}

	monthlyStore := newFakeMonthlyStore(sites()...)
	monthly, _ := newMonthlyJob(monthlyStore, &fakeMonthlyReader{numbers: map[string]MonthlySiteNumbers{"site-1": {Visitors: 3, Pageviews: 4}}}, now)
	if err := monthly.RunOnce(context.Background()); err != nil || len(monthlyStore.produced) != 1 {
		t.Fatalf("monthly: %v, %d events", err, len(monthlyStore.produced))
	}

	weeklyStore := newFakeWeeklyStore(sites()...)
	weekly, _ := newWeeklyJob(weeklyStore, &fakeWeeklyReader{numbers: map[string]WeeklySiteNumbers{"site-1": {Visitors: 3, Pageviews: 4}}}, now)
	if err := weekly.RunOnce(context.Background()); err != nil || len(weeklyStore.produced) != 1 {
		t.Fatalf("weekly: %v, %d events", err, len(weeklyStore.produced))
	}

	m, w := monthlyStore.produced[0], weeklyStore.produced[0]
	if m.typ != notifications.SummaryMonthly || w.typ != notifications.SummaryWeekly {
		t.Errorf("types %s and %s", m.typ, w.typ)
	}
	if m.opts.DedupKey != "summary_monthly:"+orgA+":2027-01" || w.opts.DedupKey != "summary_weekly:"+orgA+":2027-01-25" {
		t.Errorf("keys %q and %q", m.opts.DedupKey, w.opts.DedupKey)
	}
	if m.payload.MonthStart != "2027-01-01" || m.payload.MonthEnd != "2027-01-31" || w.payload.WeekStart != "2027-01-25" || w.payload.WeekEnd != "2027-01-31" {
		t.Errorf("periods: %s to %s and %s to %s", m.payload.MonthStart, m.payload.MonthEnd, w.payload.WeekStart, w.payload.WeekEnd)
	}
}

// TestMonthlySourcesFor: the monthly's sources are the weekly's: merged by name before ranking, the card's leftovers
// dropped, the top three, and an empty list (never nil) for no rows.
func TestMonthlySourcesFor(t *testing.T) {
	got := MonthlySourcesFor([]MonthlySource{
		{"Google", 30},
		{"Direct", 12},
		{"a.example", 11},
		{"DuckDuckGo", 9},
		{"duckduckgo.com", 8},
		{"Unknown", 50},
		{"", 40},
		{"Twitter", 2},
		{"x.com", 1},
	})
	want := []notifications.SummaryMonthlySource{
		{Label: "Google", Kind: "favicon", Domain: "google.com", Visitors: 30},
		{Label: "DuckDuckGo", Kind: "favicon", Domain: "duckduckgo.com", Visitors: 17},
		{Label: "Direct", Kind: "direct", Visitors: 12},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("merged by name, then the top three:\n got %+v\nwant %+v", got, want)
	}
	if got := MonthlySourcesFor(nil); got == nil || len(got) != 0 {
		t.Errorf("no rows is an empty list, never nil (Iris wants an array): %#v", got)
	}
}

// ── the operator's preview and test send ──

func TestMonthlySummaryPreview(t *testing.T) {
	store, reader := twoSiteMonthlyWorkspace()
	j, _ := newMonthlyJob(store, reader, time.Date(2026, 12, 15, 15, 0, 0, 0, time.UTC)) // a preview ignores the floor and the window
	pv, err := j.Preview(context.Background(), orgA, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if pv.Month != "2026-11-01" || pv.Slot != "2026-12-01T08:00:00+01:00" || pv.Due != "2026-12-01T08:00:00+01:00" || pv.Sites != 2 {
		t.Errorf("the default month is the last whole month: %+v", pv)
	}
	if pv.Payload == nil || pv.Payload.MonthStart != "2026-11-01" || pv.Payload.MonthEnd != "2026-11-30" || len(pv.Payload.Sites) != 2 {
		t.Errorf("payload %+v", pv.Payload)
	}
	if len(store.rows) != 0 || len(store.produced) != 0 {
		t.Errorf("a preview claims and sends nothing: %v, %d events", store.rows, len(store.produced))
	}

	// A named month carries its own slot, the 1st after it.
	pv, err = j.Preview(context.Background(), orgA, time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC))
	if err != nil || pv.Month != "2026-10-01" || pv.Slot != "2026-11-01T08:00:00+01:00" {
		t.Errorf("October: %+v %v", pv, err)
	}
	if pv.Payload == nil || pv.Payload.MonthEnd != "2026-10-31" {
		t.Errorf("payload %+v", pv.Payload)
	}

	if _, err := j.Preview(context.Background(), orgB, time.Time{}); !errors.Is(err, ErrMonthlySummaryNoSites) {
		t.Errorf("a workspace with no site has nothing to preview: %v", err)
	}
	reader.numbers = map[string]MonthlySiteNumbers{}
	if pv, err = j.Preview(context.Background(), orgA, time.Time{}); err != nil || pv.Payload != nil {
		t.Errorf("a quiet month previews as null: %+v %v", pv, err)
	}
}

func TestMonthlySummarySendTest(t *testing.T) {
	const member, outsider = "33333333-3333-4333-8333-333333333333", "44444444-4444-4444-8444-444444444444"
	store, reader := twoSiteMonthlyWorkspace()
	store.members[orgA] = []string{member}
	j, flags := newMonthlyJob(store, reader, time.Date(2026, 11, 15, 15, 0, 0, 0, time.UTC)) // a test ignores the floor

	if _, err := j.SendTest(context.Background(), orgA, outsider, time.Time{}); !errors.Is(err, ErrMonthlySummaryNotMember) || len(store.produced) != 0 {
		t.Fatalf("a non-member never receives a workspace's numbers: %v", err)
	}
	pv, err := j.SendTest(context.Background(), orgA, member, time.Time{})
	if err != nil || len(store.produced) != 1 {
		t.Fatalf("%v %d", err, len(store.produced))
	}
	p := store.produced[0]
	if pv.Month != "2026-10-01" || p.payload.MonthStart != "2026-10-01" || p.typ != notifications.SummaryMonthly {
		t.Errorf("the default month is the last whole month: %s", pv.Month)
	}
	if len(p.opts.Recipients) != 1 || p.opts.Recipients[0].SubjectRef != member || !strings.HasPrefix(p.opts.DedupKey, "summary_monthly:test:"+orgA+":2026-10:"+member+":") {
		t.Errorf("one named recipient and a test key that never stands in for the month: %+v", p.opts)
	}
	if p.opts.DedupKey == summaryMonthlyDedupKey(orgA, time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("a test must not use the month's own key")
	}
	if err := notifications.ValidatePayload(notifications.SummaryMonthly, p.raw); err != nil {
		t.Error(err)
	}
	if len(store.rows) != 0 {
		t.Errorf("a test claims and records nothing: %v", store.rows)
	}

	reader.numbers = map[string]MonthlySiteNumbers{}
	if _, err := j.SendTest(context.Background(), orgA, member, time.Time{}); !errors.Is(err, ErrMonthlySummaryQuiet) {
		t.Errorf("a quiet month has nothing to send: %v", err)
	}
	flags.Set(features.MonthlySummaryDisabled, true)
	if _, err := j.SendTest(context.Background(), orgA, member, time.Time{}); !errors.Is(err, ErrMonthlySummaryHeld) {
		t.Errorf("the kill switch holds a test too: %v", err)
	}
	if _, err := j.SendTest(context.Background(), orgB, member, time.Time{}); err == nil {
		t.Errorf("a workspace with no site has nothing to send")
	}
}
