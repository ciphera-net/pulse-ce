package database_test

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// PULSE-305: the Journeys producer's day read on ClickHouse (chdash.JourneyDayRowsCH over
// database.JourneyDayCHSQL) must stream exactly the rows the Postgres source streams, in the same
// order — the grouping is shared, so equal rows in equal order is equal Journeys.

// journeySeed inserts one event; referrer/country "" are NULL, dur nil is NULL. id "" mints one.
func journeySeed(t *testing.T, c *database.Client, siteID, id, session, event, path, referrer, country, device string, dur *float64, ts time.Time) string {
	t.Helper()
	if id == "" {
		id = uuid.New().String()
	}
	if _, err := c.DB().Exec(`
		INSERT INTO events (id, site_id, session_id, event_name, path, referrer, country, device_type, timestamp, duration, excluded)
		VALUES ($1, $2, $3, $4, $5, NULLIF($6, ''), NULLIF($7, ''), $8, $9, $10, false)`,
		id, siteID, session, event, path, referrer, country, device, ts, dur); err != nil {
		t.Fatalf("journeySeed: %v", err)
	}
	return id
}

// journeyFixture seeds one closed site-local day (plus rows on both sides of it) and copies the
// site to ClickHouse. Each session exercises one rule of the grouping or the row source.
func journeyFixture(t *testing.T, c *database.Client, siteID string) (dayStart, dayEnd time.Time) {
	t.Helper()
	d := rrDayStart(2)
	at := func(h, m, s int) time.Time {
		return d.Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute + time.Duration(s)*time.Second)
	}
	pv := func(id, sess, path, ref, country, device string, dur *float64, ts time.Time) string {
		return journeySeed(t, c, siteID, id, sess, "pageview", path, ref, country, device, dur, ts)
	}

	// Reload dedup, first referrer, last country / device, multi-page duration from timestamps.
	pv("", "j1", "/", "https://ref.example", "BE", "desktop", f64(5), at(10, 0, 0))
	pv("", "j1", "/a", "", "BE", "desktop", nil, at(10, 1, 0))
	pv("", "j1", "/a", "", "", "", nil, at(10, 2, 0)) // reload; no country / device: earlier ones stand
	pv("", "j1", "/b", "", "NL", "mobile", f64(7), at(10, 3, 30))
	// Single-page session: the unload ping's duration, an empty device type.
	pv("", "j2", "/solo", "", "", "", f64(42.5), at(11, 0, 0))
	// Same-microsecond tie inside a session: only the id orders them. The two ids differ in the
	// opposite direction in their two 8-byte halves, so an order on anything but the canonical
	// text (ClickHouse's native UUID comparison) puts them the other way round.
	tie := at(12, 0, 0).Add(123456 * time.Microsecond)
	pv("00000000-0000-4000-bfff-ffffffffffff", "j3", "/x", "", "BE", "desktop", nil, tie)
	pv("ffffffff-ffff-4fff-8000-000000000000", "j3", "/y", "", "DE", "tablet", nil, tie)
	pv("", "j3", "/z", "", "", "desktop", nil, at(12, 1, 0))
	// Excluded and convicted pageviews never reach a flow.
	pv("", "j4", "/kept", "", "BE", "desktop", nil, at(13, 0, 0))
	mustMarkExcluded(t, c, pv("", "j4", "/excluded", "", "BE", "desktop", nil, at(13, 1, 0)))
	conv := pv("", "j5", "/convicted", "", "BE", "desktop", nil, at(13, 30, 0))
	mustMarkConvicted(t, c, siteID, "j5", conv)
	// Custom events are not pageviews.
	journeySeed(t, c, siteID, "", "j4", "signup", "/kept", "", "BE", "desktop", nil, at(13, 2, 0))
	// Day bounds: the first instant is in, the next day's first instant is out, as is the
	// previous day's last microsecond.
	pv("", "j6", "/start", "", "", "desktop", nil, d)
	pv("", "j7", "/next-day", "", "", "desktop", nil, d.AddDate(0, 0, 1))
	pv("", "j8", "/prev-day", "", "", "desktop", nil, d.Add(-time.Microsecond))
	// Twelve distinct pages: the stored sequence and its transitions stop at ten.
	for i := 0; i < 12; i++ {
		pv("", "j9", fmt.Sprintf("/p%02d", i), "", "BE", "desktop", nil, at(14, i, 0))
	}

	chLoadSiteFixture(t, c, chRawConn(t), siteID)
	return d, d.AddDate(0, 0, 1)
}

func collectJourneyRows(t *testing.T, label string, stream func(fn func(database.JourneyEventRow) error) error) []database.JourneyEventRow {
	t.Helper()
	var out []database.JourneyEventRow
	if err := stream(func(r database.JourneyEventRow) error {
		r.Timestamp = r.Timestamp.UTC()
		out = append(out, r)
		return nil
	}); err != nil {
		t.Fatalf("%s: %v", label, err)
	}
	return out
}

func TestCHJourneyDayRowsEquivalence(t *testing.T) {
	c, siteID := rrSetup(t)
	cc := chClient(t)
	ctx := context.Background()
	dayStart, dayEnd := journeyFixture(t, c, siteID)

	pg := collectJourneyRows(t, "Postgres", func(fn func(database.JourneyEventRow) error) error {
		return database.JourneyDayRowsPGForTest(c, ctx, siteID, dayStart, dayEnd, fn)
	})
	ch := collectJourneyRows(t, "ClickHouse", func(fn func(database.JourneyEventRow) error) error {
		return cc.JourneyDayRowsCH(ctx, siteID, dayStart, dayEnd, time.Now(), 2*time.Second, fn)
	})

	// 4 (j1) + 1 (j2) + 3 (j3) + 1 (j4) + 1 (j6) + 12 (j9): excluded, convicted, custom-event and
	// out-of-day rows are not streamed by either engine.
	if len(pg) != 22 {
		t.Fatalf("Postgres streamed %d rows, want 22", len(pg))
	}
	if !reflect.DeepEqual(pg, ch) {
		for i := 0; i < len(pg) || i < len(ch); i++ {
			var a, b any
			if i < len(pg) {
				a = fmtJourneyRow(pg[i])
			}
			if i < len(ch) {
				b = fmtJourneyRow(ch[i])
			}
			if !reflect.DeepEqual(a, b) {
				t.Errorf("row %d:\n  postgres:   %v\n  clickhouse: %v", i, a, b)
			}
		}
		t.Fatal("ClickHouse rows differ from Postgres rows")
	}
	// The tie resolves by id on both engines: /x before /y.
	for i, r := range pg {
		if r.Path == "/x" && (i+1 >= len(pg) || pg[i+1].Path != "/y") {
			t.Errorf("tie order: /x is not followed by /y in %v", pg)
		}
	}
}

func fmtJourneyRow(r database.JourneyEventRow) string {
	s := func(p *string) string {
		if p == nil {
			return "<nil>"
		}
		return *p
	}
	f := func(p *float64) string {
		if p == nil {
			return "<nil>"
		}
		return fmt.Sprint(*p)
	}
	return fmt.Sprintf("%s %s ref=%s country=%s device=%s %s dur=%s", r.SessionID, r.Path, s(r.Referrer), s(r.Country), s(r.DeviceType), r.Timestamp.Format(time.RFC3339Nano), f(r.Duration))
}

// TestJourneyDayRoutesThroughClickHouse drives the producer's real entry point,
// ComputeJourneyDay, with the journeys surface on: the day is served by ClickHouse (counted) and
// equals the Postgres day, and the grouping's own rules hold on the result.
func TestJourneyDayRoutesThroughClickHouse(t *testing.T) {
	c, siteID := rrSetup(t)
	cc := chClient(t)
	ctx := context.Background()
	dayStart, dayEnd := journeyFixture(t, c, siteID)

	pgFlows, pgTrans, err := c.ComputeJourneyDay(ctx, siteID, dayStart, dayEnd) // untagged: Postgres
	if err != nil {
		t.Fatal(err)
	}

	// The router serves ClickHouse only while the client reports Available(), as in production.
	cc.StartAvailabilityProbe(25*time.Millisecond, 2*time.Second)
	for deadline := time.Now().Add(5 * time.Second); !cc.Available() && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if !cc.Available() {
		t.Fatal("setup: chdash.Client never became Available()")
	}
	database.SetJourneyCHArm(cc.JourneyCHArm(30*time.Second, 2*time.Second))
	database.SetCHReadModeResolver(chread.NewClient(chread.Config{Client: cc, Surfaces: map[string]config.CHReadMode{database.CHJourneysSurface: config.CHReadOn}}))
	t.Cleanup(func() { database.SetJourneyCHArm(nil); database.SetCHReadModeResolver(nil) })

	before := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(database.CHJourneysSurface, "clickhouse", "ok"))
	chFlows, chTrans, err := c.ComputeJourneyDay(analytics.WithSurface(ctx, database.CHJourneysSurface), siteID, dayStart, dayEnd)
	if err != nil {
		t.Fatal(err)
	}
	if after := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(database.CHJourneysSurface, "clickhouse", "ok")); after != before+1 {
		t.Fatalf("journeys clickhouse ok count %v → %v: the day was not served by ClickHouse", before, after)
	}

	sortFlows := func(fs []database.SessionFlowRecord) {
		sort.Slice(fs, func(i, j int) bool { return fs[i].SessionID < fs[j].SessionID })
		for i := range fs {
			fs[i].FlowDate = fs[i].FlowDate.UTC()
		}
	}
	sortFlows(pgFlows)
	sortFlows(chFlows)
	if !reflect.DeepEqual(pgFlows, chFlows) {
		t.Fatalf("flows differ:\n  postgres:   %+v\n  clickhouse: %+v", pgFlows, chFlows)
	}
	if !reflect.DeepEqual(pgTrans, chTrans) {
		t.Fatalf("transitions differ:\n  postgres:   %v\n  clickhouse: %v", pgTrans, chTrans)
	}

	// The grouping's rules, so two equally wrong engines cannot pass.
	by := map[string]database.SessionFlowRecord{}
	for _, f := range chFlows {
		by[f.SessionID] = f
	}
	if len(by) != 6 {
		t.Fatalf("sessions %v, want j1 j2 j3 j4 j6 j9", keys(by))
	}
	j1 := by["j1"]
	if !reflect.DeepEqual(j1.PageSequence, []string{"/", "/a", "/b"}) || j1.Pageviews != 4 || j1.DurationSeconds != 210 ||
		j1.Referrer == nil || *j1.Referrer != "https://ref.example" || j1.Country == nil || *j1.Country != "NL" ||
		j1.DeviceType == nil || *j1.DeviceType != "mobile" {
		t.Errorf("j1 = %+v", j1)
	}
	if j2 := by["j2"]; j2.DurationSeconds != 42.5 || j2.DeviceType != nil || j2.Country != nil {
		t.Errorf("j2 = %+v", j2)
	}
	if j3 := by["j3"]; !reflect.DeepEqual(j3.PageSequence, []string{"/x", "/y", "/z"}) || *j3.Country != "DE" {
		t.Errorf("j3 = %+v", j3)
	}
	if j4 := by["j4"]; !reflect.DeepEqual(j4.PageSequence, []string{"/kept"}) {
		t.Errorf("j4 = %+v", j4)
	}
	if j9 := by["j9"]; len(j9.PageSequence) != database.JourneyMaxPageSequence || j9.Pageviews != 12 || j9.ExitPath != "/p11" {
		t.Errorf("j9 = %+v", j9)
	}
	if n := chTrans[database.TransitionKey{FromPath: "/p08", ToPath: "/p09", StepIndex: 8}]; n != 1 {
		t.Errorf("transition /p08→/p09 = %d, want 1", n)
	}
	if n := chTrans[database.TransitionKey{FromPath: "/p09", ToPath: "/p10", StepIndex: 9}]; n != 0 {
		t.Errorf("transition past the cap counted %d times", n)
	}
}

func keys(m map[string]database.SessionFlowRecord) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
