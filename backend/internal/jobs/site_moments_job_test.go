package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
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

// ── fakes ──

type momentProduce struct {
	org  string
	typ  notifications.NotificationType
	raw  json.RawMessage
	link string
	key  string
}

type fakeMomentsStore struct {
	mu         sync.Mutex
	sites      []*database.Site
	ledger     map[string]database.SiteMoments
	saves      int
	produced   []momentProduce
	produceErr error
}

func (f *fakeMomentsStore) ListWeeklySummarySites(context.Context) ([]*database.Site, error) {
	return append([]*database.Site(nil), f.sites...), nil
}

func (f *fakeMomentsStore) ListSiteMoments(context.Context) (map[string]database.SiteMoments, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]database.SiteMoments{}
	for k, v := range f.ledger {
		out[k] = v
	}
	return out, nil
}

// SaveSiteMoments mirrors the SQL's forward-only rules: the mark is the greatest, the last send kept.
func (f *fakeMomentsStore) SaveSiteMoments(_ context.Context, m database.SiteMoments, _ time.Time) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if old, ok := f.ledger[m.SiteID]; ok {
		if m.CheckedThrough.Before(old.CheckedThrough) {
			return nil
		}
		if old.HighestMark > m.HighestMark {
			m.HighestMark = old.HighestMark
		}
		if m.BestDaySentOn == nil {
			m.BestDaySentOn = old.BestDaySentOn
		}
		m.FirstDay = old.FirstDay
	}
	f.ledger[m.SiteID] = m
	f.saves++
	return nil
}

func (f *fakeMomentsStore) CreateAndFanoutEvent(_ context.Context, org string, typ notifications.NotificationType, payload json.RawMessage, link, _ *string, opts messaging.ProduceOpts) (string, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.produceErr != nil {
		return "", 0, f.produceErr
	}
	if len(opts.Recipients) != 0 {
		return "", 0, errors.New("a moment is fanned out to the workspace, never addressed")
	}
	f.produced = append(f.produced, momentProduce{org: org, typ: typ, raw: payload, link: *link, key: opts.DedupKey})
	return "evt", 2, nil
}

func (f *fakeMomentsStore) byType(typ notifications.NotificationType) []momentProduce {
	var out []momentProduce
	for _, p := range f.produced {
		if p.typ == typ {
			out = append(out, p)
		}
	}
	return out
}

type fakeMomentsReader struct {
	days    map[string]int64 // YYYY-MM-DD → visitors, the site's own days
	own     string           // its first own day ("" none)
	total   int64            // visitors first..last as one range
	sources []WeeklySource
	reads   []string // "days from..to", "total from..to", "sources day"
}

func (r *fakeMomentsReader) DayVisitors(_ context.Context, _ *database.Site, first, last time.Time) (map[string]int64, string, error) {
	r.reads = append(r.reads, "days "+first.Format("2006-01-02")+".."+last.Format("2006-01-02"))
	out := map[string]int64{}
	for d, v := range r.days {
		if d >= first.Format("2006-01-02") && d <= last.Format("2006-01-02") {
			out[d] = v
		}
	}
	return out, r.own, nil
}

func (r *fakeMomentsReader) VisitorsBetween(_ context.Context, _ *database.Site, first, last time.Time) (int64, error) {
	r.reads = append(r.reads, "total "+first.Format("2006-01-02")+".."+last.Format("2006-01-02"))
	return r.total, nil
}

func (r *fakeMomentsReader) DaySources(_ context.Context, _ *database.Site, day time.Time) ([]WeeklySource, error) {
	r.reads = append(r.reads, "sources "+day.Format("2006-01-02"))
	return r.sources, nil
}

// momentsNow is Sunday 29 November 2026, noon UTC: in Brussels the newest closed day is Thursday 26 November (27 and
// 28 are still settling), as day-state's measured lag was that day.
var (
	momentsNow    = time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	momentsClosed = time.Date(2026, 11, 26, 0, 0, 0, 0, time.UTC)
	momentsFloor  = time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
)

func day(s string) time.Time {
	d, err := time.Parse("2006-01-02", s)
	if err != nil {
		panic(err)
	}
	return d
}

func dayPtr(s string) *time.Time { d := day(s); return &d }

// momentsSite is a Brussels site of workspace A created on 1 September 2026.
func momentsSite() *database.Site {
	return weeklySite("s1", orgA, "example.com", "Europe/Brussels", time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC))
}

// establishedLedger is a site read through 25 November with 70 closed days of visits, a record of 380 on 3 September
// and 950 visitors so far.
func establishedLedger() database.SiteMoments {
	return database.SiteMoments{SiteID: "s1", FirstDay: day("2026-09-01"), CheckedThrough: day("2026-11-25"),
		DaysWithVisits: 70, RecordVisitors: 380, RecordDay: dayPtr("2026-09-03"), VisitorsTotal: 950, HighestMark: 100}
}

func newMomentsJob(store *fakeMomentsStore, reader *fakeMomentsReader, now time.Time) (*SiteMomentsJob, *featurestest.Fake) {
	j := NewSiteMomentsJob(store, reader, nil, SiteMomentsConfig{NotBefore: momentsFloor, FrontendURL: "https://pulse.example/"}, func() time.Time { return now })
	flags := featurestest.New()
	flags.SetFor(features.SiteMoments, orgA, orgB)
	j.SetFlags(flags)
	return j, flags
}

func newMomentsStore(rows ...database.SiteMoments) *fakeMomentsStore {
	s := &fakeMomentsStore{sites: []*database.Site{momentsSite()}, ledger: map[string]database.SiteMoments{}}
	for _, r := range rows {
		s.ledger[r.SiteID] = r
	}
	return s
}

// ── the schedule ──

func TestNewestClosedDay(t *testing.T) {
	brussels := mustLoc(t, "Europe/Brussels")
	la := mustLoc(t, "America/Los_Angeles")
	for _, tc := range []struct {
		name string
		now  time.Time
		loc  *time.Location
		want string
	}{
		{"Sunday noon in Brussels", momentsNow, brussels, "2026-11-26"},
		// Thursday 26 ends at 23:00 UTC; it settles 50 hours later, Sunday 01:00 UTC.
		{"a minute before Thursday settles", time.Date(2026, 11, 29, 0, 59, 0, 0, time.UTC), brussels, "2026-11-25"},
		{"the minute it settles", time.Date(2026, 11, 29, 1, 0, 0, 0, time.UTC), brussels, "2026-11-26"},
		{"west of UTC", momentsNow, la, "2026-11-26"},
	} {
		if got := NewestClosedDay(tc.now, tc.loc).Format("2006-01-02"); got != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
	}
}

// ── the best day ──

// TestSiteMomentsBestDay: a new closed day above every earlier one, with 50 visitors and 60 days of history, is told
// once: the day, its visitors, the record it beat and its day, the first day, the day's top source; the ledger moves
// on and records the send.
func TestSiteMomentsBestDay(t *testing.T) {
	store := newMomentsStore(establishedLedger())
	reader := &fakeMomentsReader{days: map[string]int64{"2026-11-26": 412}, own: "2026-09-01", total: 1100,
		sources: []WeeklySource{{Referrer: "news.ycombinator.com", Visitors: 260}, {Referrer: "Direct", Visitors: 90}}}
	j, _ := newMomentsJob(store, reader, momentsNow)
	if err := j.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	best := store.byType(notifications.SiteBestDay)
	if len(best) != 1 {
		t.Fatalf("best-day emails %d, want 1", len(best))
	}
	var p notifications.SiteBestDayPayload
	if err := json.Unmarshal(best[0].raw, &p); err != nil {
		t.Fatal(err)
	}
	if p.Day != "2026-11-26" || p.Visitors != 412 || p.PreviousRecord != 380 || p.PreviousRecordDay != "2026-09-03" ||
		p.FirstDay != "2026-09-01" || p.Domain != "example.com" || p.SiteID != "s1" {
		t.Errorf("payload %+v", p)
	}
	// * Named as the dashboard's Sources card names it (a platform by its name), as the summaries name their sources.
	want := WeeklySourceFor(WeeklySource{Referrer: "news.ycombinator.com", Visitors: 260}).Label
	if p.TopSource == nil || *p.TopSource != want || p.TopSourceVisitors == nil || *p.TopSourceVisitors != 260 {
		t.Errorf("top source %v %v, want %q 260", p.TopSource, p.TopSourceVisitors, want)
	}
	if best[0].key != "site_best_day:s1:2026-11-26" || best[0].org != orgA {
		t.Errorf("key %q org %q", best[0].key, best[0].org)
	}
	u, _ := url.Parse(best[0].link)
	if u.Path != "/sites/s1" || u.Query().Get("start") != "2026-11-26" || u.Query().Get("end") != "2026-11-26" {
		t.Errorf("link %q", best[0].link)
	}
	if err := notifications.ValidatePayload(notifications.SiteBestDay, best[0].raw); err != nil {
		t.Errorf("the payload does not validate: %v", err)
	}
	row := store.ledger["s1"]
	if !row.CheckedThrough.Equal(momentsClosed) || row.RecordVisitors != 412 || row.RecordDay == nil || !row.RecordDay.Equal(momentsClosed) ||
		row.BestDaySentOn == nil || !row.BestDaySentOn.Equal(momentsClosed) || row.DaysWithVisits != 71 || row.VisitorsTotal != 1100 {
		t.Errorf("ledger %+v", row)
	}
	// 1,100 visitors passed 1,000 on the 26th too: both moments go (no cap, ruled 29-11-2026).
	if len(store.byType(notifications.SiteVisitMilestone)) != 1 {
		t.Errorf("the milestone of the same day must go too")
	}

	// The next pass reads nothing: no day closed since.
	reads := len(reader.reads)
	if err := j.RunOnce(context.Background()); err != nil || len(reader.reads) != reads || len(store.produced) != 2 {
		t.Errorf("a second pass read %d more and produced %d", len(reader.reads)-reads, len(store.produced))
	}
}

func TestSiteMomentsBestDayRules(t *testing.T) {
	for _, tc := range []struct {
		name     string
		ledger   func(*database.SiteMoments)
		visitors int64
		sent     bool
	}{
		{"a record of 50 visitors is told", func(m *database.SiteMoments) { m.RecordVisitors = 40 }, 50, true},
		{"49 visitors is no best day", func(m *database.SiteMoments) { m.RecordVisitors = 40 }, 49, false},
		{"equal to the record is no record", nil, 380, false},
		{"59 days of history is too few", func(m *database.SiteMoments) { m.DaysWithVisits = 59 }, 412, false},
		{"60 days of history is enough", func(m *database.SiteMoments) { m.DaysWithVisits = 60 }, 412, true},
		{"a record six days after the last email waits", func(m *database.SiteMoments) { m.BestDaySentOn = dayPtr("2026-11-20") }, 412, false},
		{"seven days after it is told", func(m *database.SiteMoments) { m.BestDaySentOn = dayPtr("2026-11-19") }, 412, true},
	} {
		row := establishedLedger()
		row.VisitorsTotal, row.HighestMark = 0, 1000000 // no milestone in the way
		if tc.ledger != nil {
			tc.ledger(&row)
		}
		store := newMomentsStore(row)
		reader := &fakeMomentsReader{days: map[string]int64{"2026-11-26": tc.visitors}, own: "2026-09-01", total: 5000}
		j, _ := newMomentsJob(store, reader, momentsNow)
		if err := j.RunOnce(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := len(store.byType(notifications.SiteBestDay)) == 1; got != tc.sent {
			t.Errorf("%s: sent %v, want %v", tc.name, got, tc.sent)
		}
		if tc.visitors > row.RecordVisitors && store.ledger["s1"].RecordVisitors != tc.visitors {
			t.Errorf("%s: the record must move whether told or not: %d", tc.name, store.ledger["s1"].RecordVisitors)
		}
	}
}

// TestSiteMomentsNewestRecordOnly: two record days closing in one pass are one email, the newest record, against the
// record the newest beat.
func TestSiteMomentsNewestRecordOnly(t *testing.T) {
	row := establishedLedger()
	row.CheckedThrough, row.HighestMark = day("2026-11-24"), 1000000
	store := newMomentsStore(row)
	reader := &fakeMomentsReader{days: map[string]int64{"2026-11-25": 400, "2026-11-26": 412}, own: "2026-09-01", total: 5000}
	j, _ := newMomentsJob(store, reader, momentsNow)
	if err := j.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	best := store.byType(notifications.SiteBestDay)
	if len(best) != 1 {
		t.Fatalf("%d emails, want 1", len(best))
	}
	var p notifications.SiteBestDayPayload
	_ = json.Unmarshal(best[0].raw, &p)
	if p.Day != "2026-11-26" || p.PreviousRecord != 400 || p.PreviousRecordDay != "2026-11-25" {
		t.Errorf("the newest record against the one it beat: %+v", p)
	}
}

// TestSiteMomentsTopSource: the top source is named as the dashboard names it, merged by name, and left out when the day
// has none.
func TestSiteMomentsTopSource(t *testing.T) {
	row := establishedLedger()
	row.HighestMark = 1000000
	store := newMomentsStore(row)
	reader := &fakeMomentsReader{days: map[string]int64{"2026-11-26": 412}, own: "2026-09-01", total: 5000}
	j, _ := newMomentsJob(store, reader, momentsNow)
	if err := j.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	var p notifications.SiteBestDayPayload
	_ = json.Unmarshal(store.byType(notifications.SiteBestDay)[0].raw, &p)
	if p.TopSource != nil || p.TopSourceVisitors != nil {
		t.Errorf("no sources: no top source, got %v and %v", p.TopSource, p.TopSourceVisitors)
	}
	if strings.Contains(string(store.byType(notifications.SiteBestDay)[0].raw), "top_source") {
		t.Errorf("an absent top source is left out of the payload, never sent empty")
	}
}

// ── milestones ──

// TestSiteMomentsMilestone: the visitors so far passing a mark on a fresh day is told once, with the day it passed it
// (found from the days' visitors) and the first day; the mark is recorded and never told again.
func TestSiteMomentsMilestone(t *testing.T) {
	row := establishedLedger()
	row.CheckedThrough, row.RecordVisitors = day("2026-11-23"), 100000 // no best day in the way
	store := newMomentsStore(row)
	// 960 through the 23rd; 30 on the 24th (990), 20 on the 25th (1,010: passed), 15 on the 26th.
	reader := &fakeMomentsReader{days: map[string]int64{"2026-11-24": 30, "2026-11-25": 20, "2026-11-26": 15}, own: "2026-09-01", total: 1025}
	j, _ := newMomentsJob(store, reader, momentsNow)
	if err := j.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := store.byType(notifications.SiteVisitMilestone)
	if len(got) != 1 {
		t.Fatalf("%d milestone emails, want 1", len(got))
	}
	var p notifications.SiteVisitMilestonePayload
	_ = json.Unmarshal(got[0].raw, &p)
	if p.Mark != 1000 || p.ReachedOn != "2026-11-25" || p.FirstDay != "2026-09-01" || got[0].key != "site_visit_milestone:s1:1000" {
		t.Errorf("milestone %+v key %q", p, got[0].key)
	}
	if err := notifications.ValidatePayload(notifications.SiteVisitMilestone, got[0].raw); err != nil {
		t.Errorf("the payload does not validate: %v", err)
	}
	if got[0].link != "https://pulse.example/sites/s1" {
		t.Errorf("link %q", got[0].link)
	}
	if store.ledger["s1"].HighestMark != 1000 {
		t.Errorf("highest mark %d", store.ledger["s1"].HighestMark)
	}
	if reader.reads[1] != "total 2026-09-01..2026-11-26" {
		t.Errorf("the visitors so far are one range from the first day: %v", reader.reads)
	}
}

// TestSiteMomentsMilestoneNeverTwice: a total that fell after the retention purge, then rose past the mark again, is no
// milestone; nor is a mark already recorded.
func TestSiteMomentsMilestoneNeverTwice(t *testing.T) {
	row := establishedLedger()
	row.HighestMark, row.RecordVisitors = 1000, 100000
	store := newMomentsStore(row)
	reader := &fakeMomentsReader{days: map[string]int64{"2026-11-26": 40}, own: "2026-09-01", total: 1005}
	j, _ := newMomentsJob(store, reader, momentsNow)
	if err := j.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(store.produced) != 0 || store.ledger["s1"].HighestMark != 1000 {
		t.Errorf("a recorded mark is never told again: %d emails, mark %d", len(store.produced), store.ledger["s1"].HighestMark)
	}
}

// ── what is news ──

// TestSiteMomentsFirstPassRecordsThePast: a site's first pass reads its whole history and records every record day and
// mark already passed without an email; only a moment of the last week, after the floor, is told.
func TestSiteMomentsFirstPassRecordsThePast(t *testing.T) {
	days := map[string]int64{}
	for d := day("2026-09-01"); !d.After(momentsClosed); d = d.AddDate(0, 0, 1) {
		days[d.Format("2006-01-02")] = 20
	}
	days["2026-09-15"] = 300 // the record, long ago
	reader := &fakeMomentsReader{days: days, own: "2026-09-01", total: 1800 + 280}
	store := newMomentsStore()
	j, _ := newMomentsJob(store, reader, momentsNow)
	if err := j.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(store.produced) != 0 {
		t.Errorf("a first pass tells nothing that passed before the last week: %d emails", len(store.produced))
	}
	row := store.ledger["s1"]
	if !row.FirstDay.Equal(day("2026-09-01")) || row.RecordVisitors != 300 || !row.RecordDay.Equal(day("2026-09-15")) ||
		row.HighestMark != 1000 || row.DaysWithVisits != 87 || !row.CheckedThrough.Equal(momentsClosed) {
		t.Errorf("ledger %+v", row)
	}
	if reader.reads[0] != "days 2026-09-01..2026-11-26" {
		t.Errorf("the first pass reads from the site's creation: %v", reader.reads)
	}

	// A first pass whose mark was passed this week tells it.
	days2 := map[string]int64{"2026-11-23": 40, "2026-11-24": 50, "2026-11-25": 30}
	store = newMomentsStore()
	reader = &fakeMomentsReader{days: days2, own: "2026-11-23", total: 120}
	j, _ = newMomentsJob(store, reader, momentsNow)
	if err := j.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := store.byType(notifications.SiteVisitMilestone); len(got) != 1 {
		t.Fatalf("a new site's first 100 this week is news: %d", len(got))
	}
}

// TestSiteMomentsFloor: a moment of a day before SITE_MOMENTS_NOT_BEFORE is recorded, never told.
func TestSiteMomentsFloor(t *testing.T) {
	row := establishedLedger()
	store := newMomentsStore(row)
	reader := &fakeMomentsReader{days: map[string]int64{"2026-11-26": 412}, own: "2026-09-01", total: 1100}
	j := NewSiteMomentsJob(store, reader, nil, SiteMomentsConfig{NotBefore: time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC)}, func() time.Time { return momentsNow })
	flags := featurestest.New()
	flags.SetFor(features.SiteMoments, orgA)
	j.SetFlags(flags)
	if err := j.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(store.produced) != 0 || store.ledger["s1"].RecordVisitors != 412 || store.ledger["s1"].HighestMark != 1000 {
		t.Errorf("before the floor: %d emails, ledger %+v", len(store.produced), store.ledger["s1"])
	}
}

// TestSiteMomentsBeta: a site of a workspace outside the beta is not read and leaves no row.
func TestSiteMomentsBeta(t *testing.T) {
	store := newMomentsStore()
	reader := &fakeMomentsReader{days: map[string]int64{"2026-11-26": 40}, own: "2026-11-26", total: 40}
	j, flags := newMomentsJob(store, reader, momentsNow)
	flags.SetFor(features.SiteMoments, orgB)
	if err := j.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(reader.reads) != 0 || len(store.ledger) != 0 {
		t.Errorf("outside the beta: %v read, %d rows", reader.reads, len(store.ledger))
	}
}

// TestSiteMomentsNoVisitsYet: a site with no visit yet leaves no row, and is read again when a day closes.
func TestSiteMomentsNoVisitsYet(t *testing.T) {
	store := newMomentsStore()
	reader := &fakeMomentsReader{days: map[string]int64{}, own: "2026-09-01"}
	j, _ := newMomentsJob(store, reader, momentsNow)
	if err := j.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(store.ledger) != 0 || len(store.produced) != 0 {
		t.Errorf("no visits: %d rows, %d emails", len(store.ledger), len(store.produced))
	}
}

// ── failures ──

// TestSiteMomentsEmailsBeforeTheLedger: a produce that fails for now leaves the ledger as it was, and the next pass
// sends; a refusal for good advances it with no send recorded.
func TestSiteMomentsEmailsBeforeTheLedger(t *testing.T) {
	row := establishedLedger()
	row.HighestMark = 1000000
	store := newMomentsStore(row)
	store.produceErr = errors.New("iris unreachable")
	reader := &fakeMomentsReader{days: map[string]int64{"2026-11-26": 412}, own: "2026-09-01", total: 5000}
	j, _ := newMomentsJob(store, reader, momentsNow)
	if err := j.RunOnce(context.Background()); err == nil {
		t.Error("a failed produce must fail the pass")
	}
	if store.saves != 0 || !store.ledger["s1"].CheckedThrough.Equal(day("2026-11-25")) {
		t.Errorf("the ledger must not move past an unsent email: %+v", store.ledger["s1"])
	}
	store.produceErr = nil
	if err := j.RunOnce(context.Background()); err != nil || len(store.byType(notifications.SiteBestDay)) != 1 {
		t.Errorf("the next pass sends: %v, %d", err, len(store.produced))
	}

	store = newMomentsStore(row)
	store.produceErr = &messaging.APIError{Status: 422, Body: messaging.ErrorBody{Error: messaging.ErrorDetail{Code: "payload_invalid", Terminal: true}}}
	j, _ = newMomentsJob(store, reader, momentsNow)
	if err := j.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if r := store.ledger["s1"]; !r.CheckedThrough.Equal(momentsClosed) || r.BestDaySentOn != nil {
		t.Errorf("refused for good: the ledger moves on, no send recorded: %+v", r)
	}
}

func TestSiteMomentsTickHonoursTheKillSwitches(t *testing.T) {
	for _, sw := range []string{features.SiteMomentsDisabled, features.CustomerEmailDisabled} {
		store := newMomentsStore(establishedLedger())
		reader := &fakeMomentsReader{days: map[string]int64{"2026-11-26": 412}, own: "2026-09-01", total: 1100}
		j, flags := newMomentsJob(store, reader, momentsNow)
		flags.Set(sw, true)
		j.tick(context.Background())
		if len(reader.reads) != 0 || len(store.produced) != 0 || store.saves != 0 {
			t.Errorf("%s engaged: nothing read, sent or saved", sw)
		}
	}
	store := newMomentsStore(establishedLedger())
	reader := &fakeMomentsReader{days: map[string]int64{"2026-11-26": 412}, own: "2026-09-01", total: 1100}
	j, flags := newMomentsJob(store, reader, momentsNow)
	flags.Set(features.DailySummaryDisabled, true)
	j.tick(context.Background())
	if len(store.produced) != 2 {
		t.Errorf("the daily summary's switch must not stop the moments: %d", len(store.produced))
	}
}

func TestStartSiteMomentsNeedsItsFlags(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("StartSiteMoments without flags must panic: a job that sends and cannot be stopped")
		}
	}()
	j, _ := newMomentsJob(newMomentsStore(), &fakeMomentsReader{}, momentsNow)
	StartSiteMoments(context.Background(), j, nil)
}
