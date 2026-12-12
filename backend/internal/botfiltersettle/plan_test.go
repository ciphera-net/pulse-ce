package botfiltersettle

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/botfilter"
)

var t0 = time.Date(2026, 11, 25, 9, 0, 0, 0, time.UTC)

func crawler(site, session string, at time.Time) VisitRow {
	return VisitRow{SiteID: site, SessionID: session, First: at, Last: at, Visit: botfilter.Visit{
		Device: botfilter.Device{Browser: "Chrome", OS: "Windows", Type: "desktop", ViewportW: 1812, ViewportH: 776,
			Language: "en-US", Timezone: "Europe/Berlin", Country: "US"},
		Start: at, Pageviews: 1,
	}}
}

func reader(site, session string, at time.Time) VisitRow {
	return VisitRow{SiteID: site, SessionID: session, First: at, Last: at.Add(3 * time.Minute), Visit: botfilter.Visit{
		Device: botfilter.Device{Browser: "Safari", OS: "iOS", Type: "mobile", ViewportW: 390, ViewportH: 699,
			Language: "nl-BE", Timezone: "Europe/Brussels", Country: "BE"},
		Start: at, Pageviews: 3, EngagedSeconds: 140, MaxScroll: 80,
	}}
}

func TestPlanHoldsFilteredVisitsOnce(t *testing.T) {
	visits := []VisitRow{crawler("s1", "a", t0), reader("s1", "b", t0), crawler("s1", "c", t0)}
	settled := t0.Add(time.Hour)

	writes, st := Plan(visits, nil, settled, settled)
	if st.Visits != 3 || st.Added != 2 || st.Released != 0 || st.Filtered[botfilter.NoSignOfLife] != 2 {
		t.Fatalf("stats %+v", st)
	}
	for _, w := range writes {
		if w.Rule != botfilter.NoSignOfLife || w.SessionID == "b" {
			t.Errorf("unexpected write %+v", w)
		}
	}

	// * The next pass sees its own holds and writes nothing.
	holds := []Hold{{"s1", "a", botfilter.NoSignOfLife.VerdictID()}, {"s1", "c", botfilter.NoSignOfLife.VerdictID()}}
	if writes, _ := Plan(visits, holds, settled, settled); len(writes) != 0 {
		t.Fatalf("a repeated pass must write nothing, got %+v", writes)
	}
}

func TestPlanWaitsForQuietVisits(t *testing.T) {
	visits := []VisitRow{crawler("s1", "a", t0)}
	writes, st := Plan(visits, nil, t0, t0) // last event == settledBefore: still in progress
	if len(writes) != 0 || st.Waiting != 1 || st.Visits != 0 {
		t.Fatalf("an unsettled visit must wait: %+v %+v", writes, st)
	}
}

func TestPlanReleasesOnlyItsOwnHolds(t *testing.T) {
	settled := t0.Add(time.Hour)
	// * b was held by this loop, then came back and read: released.
	// * d is held by the previous system: never touched, even though the rules would let it count.
	visits := []VisitRow{reader("s1", "b", t0), reader("s1", "d", t0)}
	holds := []Hold{{"s1", "b", botfilter.NoSignOfLife.VerdictID()}, {"s1", "d", "6f0a7c1e-1111-4222-8333-944455556666"}}
	writes, st := Plan(visits, holds, settled, settled)
	if st.Released != 1 || len(writes) != 1 || writes[0].SessionID != "b" || writes[0].Rule != botfilter.None {
		t.Fatalf("got %+v %+v", writes, st)
	}
}

func TestPlanRepeatedFingerprintIsPerSiteAndDay(t *testing.T) {
	settled := t0.Add(48 * time.Hour)
	var visits []VisitRow
	twin := func(site, id string, at time.Time) VisitRow {
		v := crawler(site, id, at)
		v.Visit.Device.ViewportW, v.Visit.Device.ViewportH, v.Visit.Device.Timezone, v.Visit.Device.Country = 1280, 1200, "Asia/Shanghai", "CN"
		v.Visit.EngagedSeconds = 4 // not lifeless: only the day rule can catch it
		return v
	}
	// * 12 on day one and 12 on day two on site s1, 12 on site s2: no group reaches 20.
	for i := 0; i < 12; i++ {
		visits = append(visits, twin("s1", "d1-"+string(rune('a'+i)), t0), twin("s1", "d2-"+string(rune('a'+i)), t0.Add(24*time.Hour)),
			twin("s2", "x-"+string(rune('a'+i)), t0))
	}
	if writes, _ := Plan(visits, nil, settled, settled); len(writes) != 0 {
		t.Fatalf("groups split across days or sites must not add up: %d writes", len(writes))
	}
	for i := 12; i < 20; i++ {
		visits = append(visits, twin("s1", "d1-"+string(rune('a'+i)), t0.Add(time.Hour)))
	}
	writes, st := Plan(visits, nil, settled, settled)
	if st.Filtered[botfilter.RepeatedFingerprint] != 20 || len(writes) != 20 {
		t.Fatalf("20 lifeless twins on one site and day: %+v", st)
	}
}

// * An operator's release is enforced by every pass (botfilter_releases): the visit is never held, a bot
// * filter hold on it is taken off whether it has settled or not (a pass that raced the release can have
// * written one after the release's tombstone), a hold the previous system wrote is still never touched,
// * and the visit stays in its day, so its fingerprint group keeps the same verdict for everyone else.
func TestPlanNeverHoldsAReleasedVisit(t *testing.T) {
	settled := t0.Add(time.Hour)
	release := func(v VisitRow) VisitRow { v.Released = true; return v }

	// * a: filtered by the rules, released, not held: nothing is written.
	// * b: filtered, released, held by this loop (the race): its hold is taken off.
	// * c: released, still in progress, held by this loop: taken off without waiting.
	// * d: released, held by the previous system: untouched.
	inProgress := crawler("s1", "c", settled)
	visits := []VisitRow{release(crawler("s1", "a", t0)), release(crawler("s1", "b", t0)), release(inProgress), release(reader("s1", "d", t0))}
	holds := []Hold{{"s1", "b", botfilter.NoSignOfLife.VerdictID()}, {"s1", "c", botfilter.ClockMismatch.VerdictID()},
		{"s1", "d", "6f0a7c1e-1111-4222-8333-944455556666"}}
	writes, st := Plan(visits, holds, settled, settled)
	if st.Added != 0 || st.Released != 2 || st.Exempt != 3 || st.Waiting != 1 || st.Filtered[botfilter.NoSignOfLife] != 0 {
		t.Fatalf("stats %+v", st)
	}
	if len(writes) != 2 || writes[0].SessionID != "b" || writes[1].SessionID != "c" ||
		writes[0].Rule != botfilter.None || writes[1].Rule != botfilter.None {
		t.Fatalf("want tombstones for b and c only, got %+v", writes)
	}

	// * Twenty lifeless twins, one of them released: the other nineteen are still held under the day rule.
	twin := func(id string) VisitRow {
		v := crawler("s2", id, t0)
		v.Visit.Device.ViewportW, v.Visit.Device.ViewportH, v.Visit.Device.Timezone, v.Visit.Device.Country = 1280, 1200, "Asia/Shanghai", "CN"
		v.Visit.EngagedSeconds = 4
		return v
	}
	var group []VisitRow
	for i := 0; i < 20; i++ {
		group = append(group, twin("t-"+string(rune('a'+i))))
	}
	group[7].Released = true
	writes, st = Plan(group, nil, settled, settled)
	if len(writes) != 19 || st.Filtered[botfilter.RepeatedFingerprint] != 19 || st.Exempt != 1 {
		t.Fatalf("a release must not change its group's verdict for the others: %d writes, %+v", len(writes), st)
	}
	for _, w := range writes {
		if w.SessionID == group[7].SessionID {
			t.Fatalf("the released twin was held: %+v", w)
		}
	}
}

// clickless is the shape no_input_navigation filters: a desktop visit through two pages whose reports
// carried the input bits and saw none.
func clickless(site, session string, first, last time.Time) VisitRow {
	v := crawler(site, session, first)
	v.Last = last
	v.Visit.Pageviews, v.Visit.EngagedSeconds, v.Visit.InputReported = 2, 4, true
	return v
}

// foreign is a one-page desktop visit that clock_mismatch filters: a Berlin clock from the United States, a minute
// and ten seconds on the page, and nothing that shows a person (no input the script could prove).
func foreign(site, session string, at time.Time) VisitRow {
	v := crawler(site, session, at)
	v.Visit.EngagedSeconds = 70
	return v
}

// The rules that read one visit's own facts do not wait for it to be over: a visit they filter is held once
// quiet for EarlyQuiet. A visit still in progress that they do not filter waits, and so does repeated_fingerprint,
// which needs the whole day.
func TestPlanHoldsEarlyRulesWithinMinutes(t *testing.T) {
	now := t0.Add(time.Hour)
	settled, early := now.Add(-Quiet), now.Add(-EarlyQuiet)
	quiet9 := now.Add(-9 * time.Minute)

	phone := clickless("s1", "phone", quiet9.Add(-20*time.Second), quiet9)
	phone.Visit.Device.Type, phone.Visit.Device.OS = "mobile", "Android"
	given := clickless("s1", "given", quiet9.Add(-20*time.Second), quiet9)
	given.Released = true
	previous := clickless("s1", "previous", quiet9.Add(-20*time.Second), quiet9)
	local := foreign("s1", "local", quiet9) // a clock the country uses: no rule filters it
	local.Visit.Device.Timezone = "America/New_York"
	visits := []VisitRow{
		clickless("s1", "bot", quiet9.Add(-20*time.Second), quiet9),
		crawler("s1", "lifeless", quiet9),
		foreign("s1", "foreign", quiet9),
		local,
		clickless("s1", "recent", now.Add(-3*time.Minute), now.Add(-2*time.Minute)), // quiet 2 minutes: waits
		phone, given, previous,
	}
	// * Twenty twins in progress that only the day rule would catch: no early rule filters them, so none is held.
	for i := 0; i < 20; i++ {
		v := crawler("s2", "twin-"+string(rune('a'+i)), quiet9)
		v.Visit.Device.ViewportW, v.Visit.Device.ViewportH, v.Visit.Device.Timezone, v.Visit.Device.Country = 1280, 1200, "Asia/Shanghai", "CN"
		v.Visit.EngagedSeconds = 4
		visits = append(visits, v)
	}
	holds := []Hold{{"s1", "previous", "6f0a7c1e-1111-4222-8333-944455556666"}}

	writes, st := Plan(visits, holds, settled, early)
	want := map[string]botfilter.Rule{"bot": botfilter.NoInputNavigation, "lifeless": botfilter.NoSignOfLife, "foreign": botfilter.ClockMismatch}
	if len(writes) != len(want) {
		t.Fatalf("want early holds on bot, lifeless and foreign, got %+v", writes)
	}
	for _, w := range writes {
		if want[w.SessionID] != w.Rule || w.Rule == botfilter.None {
			t.Errorf("unexpected write %+v", w)
		}
	}
	if st.Added != 3 || st.Early != 3 || st.Waiting != len(visits) || st.Visits != 0 {
		t.Fatalf("stats %+v", st)
	}
	// * The next pass sees its own holds and writes nothing.
	for _, w := range writes {
		holds = append(holds, Hold{w.SiteID, w.SessionID, w.Rule.VerdictID()})
	}
	if writes, _ := Plan(visits, holds, settled, early); len(writes) != 0 {
		t.Fatalf("a repeated pass must write nothing, got %+v", writes)
	}
}

// A visit an early rule holds counts again on the first pass that no longer finds it filtered, while it is still
// in progress: the person clicked, scrolled or stayed, so the visit is not made to wait out another quiet period.
// That holds for a hold a settled pass wrote too, when the visitor comes back the same day. A hold under any other
// verdict waits.
func TestPlanGivesBackAnEarlyHoldWhenTheVisitShowsLife(t *testing.T) {
	now := t0.Add(time.Hour)
	settled, early := now.Add(-Quiet), now.Add(-EarlyQuiet)
	active := now.Add(-time.Minute)

	clicked := clickless("s1", "clicked", now.Add(-12*time.Minute), active)
	clicked.Visit.InputSeen = true
	still := clickless("s1", "still", now.Add(-12*time.Minute), active) // a third silent page: stays held
	still.Visit.Pageviews = 3
	stayed := foreign("s1", "stayed", now.Add(-12*time.Minute)) // came back and read with the mouse: a person shown
	stayed.Last, stayed.Visit.EngagedSeconds, stayed.Visit.InputReported, stayed.Visit.InputSeen = active, 75, true, true
	returned := reader("s1", "returned", now.Add(-50*time.Minute)) // held when it settled, back and reading
	returned.Last = active
	grouped := reader("s1", "grouped", now.Add(-12*time.Minute)) // held by the day rule: waits for Quiet
	grouped.Last = active
	manual := reader("s1", "manual", now.Add(-12*time.Minute)) // held by an operator: never touched here
	manual.Last = active
	holds := []Hold{
		{"s1", "clicked", botfilter.NoInputNavigation.VerdictID()},
		{"s1", "still", botfilter.NoInputNavigation.VerdictID()},
		{"s1", "stayed", botfilter.ClockMismatch.VerdictID()},
		{"s1", "returned", botfilter.NoSignOfLife.VerdictID()},
		{"s1", "grouped", botfilter.RepeatedFingerprint.VerdictID()},
		{"s1", "manual", botfilter.ManualVerdictID()},
	}
	writes, st := Plan([]VisitRow{clicked, still, stayed, returned, grouped, manual}, holds, settled, early)
	want := map[string]bool{"clicked": true, "returned": true, "stayed": true}
	if len(writes) != len(want) || st.Released != len(want) {
		t.Fatalf("want clicked, returned and stayed given back, got %+v %+v", writes, st)
	}
	for _, w := range writes {
		if !want[w.SessionID] || w.Rule != botfilter.None || w.Verdict != "" {
			t.Errorf("unexpected write %+v", w)
		}
	}
}

// Once the visit is over, a hold an early rule wrote is stored under the first rule the whole visit matches, as
// a hold written then would be; a hold under a day rule is left as it is.
func TestPlanRewritesAnEarlyHoldUnderTheFirstRule(t *testing.T) {
	settled := t0.Add(time.Hour)
	hosted := clickless("s1", "hosted", t0, t0.Add(20*time.Second)) // also a hosting network: datacenter first
	hosted.Visit.Datacenter = true
	plain := clickless("s1", "plain", t0, t0.Add(20*time.Second))
	moved := clickless("s1", "moved", t0, t0.Add(20*time.Second))     // held under no_sign_of_life, now two pages
	grouped := clickless("s1", "grouped", t0, t0.Add(20*time.Second)) // held by the day rule, which no longer matches
	holds := []Hold{
		{"s1", "hosted", botfilter.NoInputNavigation.VerdictID()},
		{"s1", "plain", botfilter.NoInputNavigation.VerdictID()},
		{"s1", "moved", botfilter.NoSignOfLife.VerdictID()},
		{"s1", "grouped", botfilter.RepeatedFingerprint.VerdictID()},
	}
	writes, st := Plan([]VisitRow{hosted, plain, moved, grouped}, holds, settled, settled)
	if len(writes) != 2 || st.Added != 2 ||
		writes[0].SessionID != "hosted" || writes[0].Rule != botfilter.Datacenter ||
		writes[1].SessionID != "moved" || writes[1].Rule != botfilter.NoInputNavigation {
		t.Fatalf("want hosted under datacenter and moved under no_input_navigation, got %+v %+v", writes, st)
	}
}

// waiter is the one-page wait (a branch of no_sign_of_life): a desktop visit of one page that stayed open four
// seconds while its reports carried the input bits and saw none, arriving with no referrer, from a browser that
// lists one language.
func waiter(site, session string, at time.Time) VisitRow {
	v := crawler(site, session, at)
	v.Visit.Device.Timezone = "America/New_York" // a clock the country uses: only the wait can catch it
	v.Visit.EngagedSeconds, v.Visit.InputReported, v.Visit.Channel = 4, true, "Direct"
	return v
}

// The one-page wait is an early rule's shape: held once quiet for EarlyQuiet, like the others. A reader whose browser
// lists several languages from an address with a city is not held, and neither is a search arrival.
func TestPlanHoldsTheOnePageWaitEarly(t *testing.T) {
	now := t0.Add(time.Hour)
	quiet9 := now.Add(-9 * time.Minute)
	reader := waiter("s1", "reader", quiet9)
	reader.Visit.SeveralLanguages = true
	hidden := waiter("s1", "hidden", quiet9) // several languages, but no city
	hidden.Visit.SeveralLanguages, hidden.Visit.NoCity = true, true
	searcher := waiter("s1", "searcher", quiet9)
	searcher.Visit.Channel = "Organic Search"
	writes, st := Plan([]VisitRow{waiter("s1", "bot", quiet9), reader, hidden, searcher}, nil, now.Add(-Quiet), now.Add(-EarlyQuiet))
	if len(writes) != 2 || st.Early != 2 || writes[0].SessionID != "bot" || writes[1].SessionID != "hidden" ||
		writes[0].Rule != botfilter.NoSignOfLife || writes[1].Rule != botfilter.NoSignOfLife {
		t.Fatalf("want bot and hidden held early under no_sign_of_life, got %+v %+v", writes, st)
	}
}

// "No city" is a fact only on a site that keeps cities: everywhere else every visit has none, and a value left from
// an earlier read is cleared.
func TestMarkNoCityOnlyWhereTheSiteKeepsCities(t *testing.T) {
	rows := []VisitRow{{SiteID: "full"}, {SiteID: "full", HasCity: true}, {SiteID: "country"}}
	rows[2].Visit.NoCity = true
	markNoCity(rows, map[string]bool{"full": true})
	if !rows[0].Visit.NoCity || rows[1].Visit.NoCity || rows[2].Visit.NoCity {
		t.Fatalf("got %v %v %v, want true false false", rows[0].Visit.NoCity, rows[1].Visit.NoCity, rows[2].Visit.NoCity)
	}
}

// A pass adds Postgres's facts to the visits it judges: the releases, and "no city" from the sites' settings.
func TestEnrichAddsReleasesAndNoCity(t *testing.T) {
	s := &Settler{
		Released: func(_ context.Context, sites []string) (map[string]bool, error) {
			return map[string]bool{"full|gone": true}, nil
		},
		Cities: func(_ context.Context, sites []string) (map[string]bool, error) {
			if len(sites) != 2 {
				t.Errorf("asked for %v, want both sites", sites)
			}
			return map[string]bool{"full": true}, nil
		},
	}
	kept := []VisitRow{{SiteID: "full", SessionID: "gone"}, {SiteID: "full", SessionID: "placed", HasCity: true},
		{SiteID: "country", SessionID: "x"}}
	if err := s.enrich(context.Background(), kept, map[string]bool{"full": true, "country": true}); err != nil {
		t.Fatal(err)
	}
	if !kept[0].Released || kept[1].Released || !kept[0].Visit.NoCity || kept[1].Visit.NoCity || kept[2].Visit.NoCity {
		t.Fatalf("got %+v", kept)
	}
	s.Cities = func(context.Context, []string) (map[string]bool, error) { return nil, errors.New("down") }
	if err := s.enrich(context.Background(), kept, map[string]bool{"full": true}); err == nil {
		t.Fatal("a failed settings read must fail the pass")
	}
}
