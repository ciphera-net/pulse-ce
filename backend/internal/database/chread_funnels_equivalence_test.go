package database_test

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/ciphera/pulse-backend/internal/analytics"
	"github.com/ciphera/pulse-backend/internal/analytics/chfilter"
	"github.com/ciphera/pulse-backend/internal/analytics/chread"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
	"github.com/ciphera/pulse-backend/internal/metrics"
)

// PULSE-236 Track D: the per-day funnel primitive on ClickHouse (chdash.FunnelDayStatsCH over
// database.FunnelDayCHSQL) must return exactly what the Postgres primitive returns
// (queryFunnelDayStats): the same reach per step and the same multiset of transition samples.

// funnelSeed inserts one event with an optional JSON properties literal (cast to jsonb, so a bad
// literal fails at seed time) and country.
func funnelSeed(t *testing.T, c *database.Client, siteID, session, visitor, event, path, country, props string, ts time.Time) string {
	t.Helper()
	id := uuid.New().String()
	var p any
	if props != "" {
		p = props
	}
	if _, err := c.DB().Exec(`
		INSERT INTO events (id, site_id, session_id, visitor_id, event_name, path, country, device_type, timestamp, excluded, properties)
		VALUES ($1, $2, $3, NULLIF($4, ''), $5, $6, NULLIF($7, ''), 'desktop', $8, false, $9::jsonb)`,
		id, siteID, session, visitor, event, path, country, ts, p); err != nil {
		t.Fatalf("funnelSeed: %v", err)
	}
	return id
}

func sortedCopy(xs []float64) []float64 {
	out := append([]float64(nil), xs...)
	sort.Float64s(out)
	return out
}

func assertFunnelDayEqual(t *testing.T, label string, pg, ch *database.FunnelDayRollup) {
	t.Helper()
	if len(pg.Reached) != len(ch.Reached) {
		t.Fatalf("%s: %d Postgres steps, %d ClickHouse steps", label, len(pg.Reached), len(ch.Reached))
	}
	for i := range pg.Reached {
		if pg.Reached[i] != ch.Reached[i] {
			t.Errorf("%s step %d reached: pg %d, ch %d", label, i+1, pg.Reached[i], ch.Reached[i])
		}
	}
	cmp := func(kind string, a, b [][]float64) {
		for i := range a {
			x, y := sortedCopy(a[i]), sortedCopy(b[i])
			if len(x) != len(y) {
				t.Errorf("%s step %d %s samples: pg %v, ch %v", label, i+1, kind, x, y)
				continue
			}
			for j := range x {
				if math.Abs(x[j]-y[j]) > 1e-9*math.Max(1, math.Abs(x[j])) {
					t.Errorf("%s step %d %s sample %d: pg %v, ch %v", label, i+1, kind, j, x[j], y[j])
				}
			}
		}
	}
	cmp("prev", pg.FromPrevTimes, ch.FromPrevTimes)
	cmp("entry", pg.FromEntryTimes, ch.FromEntryTimes)
}

// funnelFix is the shared funnel fixture: one closed site-local day (and its successor for the
// look-ahead) seeded in Postgres and copied to ClickHouse, and the funnels the tests run over it.
type funnelFix struct {
	day                                                   time.Time
	pageFunnel, portable, revisit, eventFunnel, exactText []database.FunnelStep
}

func funnelFixture(t *testing.T, c *database.Client, siteID string) funnelFix {
	t.Helper()
	d := rrDayStart(2) // a closed site-local day; its successor holds the look-ahead events
	at := func(h, m, s int) time.Time {
		return d.Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute + time.Duration(s)*time.Second)
	}
	next := func(h, m, s int) time.Time { return at(24+h, m, s) }

	// ── Page funnel: exact "/", contains "pricing-50%_off" (case-insensitive, % and _ literal),
	// regex "^/checkout/(done|ok)$".
	pv := func(sess, vis, path, country string, ts time.Time) string {
		return funnelSeed(t, c, siteID, sess, vis, "pageview", path, country, "", ts)
	}
	pv("pa", "v1", "/", "BE", at(10, 0, 0))
	pv("pa", "v1", "/Pricing-50%_off", "BE", at(10, 1, 0))
	pv("pa", "v1", "/checkout/done", "BE", at(10, 2, 0))
	pv("pb", "v2", "/pricing-50%_off", "DE", at(9, 0, 0)) // step 2 before the entry
	pv("pb", "v2", "/", "DE", at(9, 5, 0))
	pv("pb", "v2", "/checkout/ok", "DE", at(9, 6, 0))
	pv("pc", "v3", "/", "BE", at(11, 0, 0))
	pv("pc", "v3", "/x-pricing-50%_off-y", "BE", at(11, 0, 0)) // same instant: not strictly later
	pv("pc", "v3", "/x-pricing-50%_off-y", "BE", at(11, 0, 30))
	pv("pd", "v4", "/", "DE", at(23, 50, 0))
	pv("pd", "v4", "/pricing-50%_off", "DE", next(0, 10, 0)) // after midnight, inside the look-ahead
	pv("pe", "v5", "/", "BE", next(0, 5, 0))                 // entry after the day: not this day's
	pv("pf", "v6", "/", "BE", at(8, 0, 0))
	pv("pf", "v6", "/pricing-50%_off", "BE", at(8, 1, 0))
	pv("pf", "v6", "/checkout/done", "BE", next(10, 0, 1)) // 26 h + 1 s after the entry: too late
	ex := pv("pg", "v7", "/", "BE", at(12, 0, 0))
	mustMarkExcluded(t, c, ex)
	pv("ph", "v8", "/", "BE", at(13, 0, 0))
	pv("ph", "v8", "/pricing-50X_off", "BE", at(13, 1, 0)) // % is literal: no match
	// Revisit funnel material.
	pv("ra", "v9", "/", "BE", at(14, 0, 0))
	pv("ra", "v9", "/about", "BE", at(14, 1, 0))
	pv("ra", "v9", "/", "BE", at(14, 2, 0))
	pv("rb", "v10", "/", "DE", at(15, 0, 0))
	pv("rb", "v10", "/", "DE", at(15, 1, 0))
	pv("rb", "v10", "/about", "DE", at(15, 2, 0))

	// ── Event funnel material.
	ev := func(sess, event, props string, ts time.Time) {
		funnelSeed(t, c, siteID, sess, "ev-"+sess, event, "/", "BE", props, ts)
	}
	ev("s1", "signup", `{"plan": "pro", "source": "Newsletter"}`, at(16, 0, 0))
	ev("s1", "purchase", `{"amount": 49, "coupon": "SPRING"}`, at(16, 5, 0))
	ev("s2", "signup", `{"plan": "pro", "source": "ads"}`, at(16, 10, 0))
	ev("s3", "signup", `{"plan": "pro", "source": "news"}`, at(16, 20, 0))
	ev("s3", "purchase", `{"amount": 0}`, at(16, 21, 0)) // amount is "0": is_not fails
	ev("s4", "signup", `{"plan": "pro", "source": "news"}`, at(16, 30, 0))
	ev("s4", "purchase", "", at(16, 31, 0)) // NULL properties: is_not and not_contains hold
	ev("s5", "signup", `{"plan": 1, "source": "news"}`, at(16, 40, 0))
	ev("s6", "signup", `{"plan": "pro", "source": "NEWS-x"}`, at(16, 50, 0))
	ev("s6", "purchase", `{"amount": 10, "coupon": "FREEBIE"}`, at(16, 51, 0)) // not_contains fails
	ev("s7", "signup", `{"a": {"plan": "pro"}, "plan": "basic", "source": "news"}`, at(17, 0, 0))
	// Exact `->>` text where a re-serialising extractor would differ (25.8's JSONExtractString
	// returns 1.50 as "1.5", nested values without jsonb's spacing, and '' — not NULL — for a JSON
	// null or a missing key): a decimal with a trailing zero, a nested object, and an absent key
	// under is_not "" (NULL is "not equal" in Postgres).
	ev("s8", "signup", `{"plan": "pro"}`, at(18, 0, 0))
	ev("s8", "purchase", `{"price": 1.50}`, at(18, 1, 0))
	ev("s8", "refund", `{"meta": {"x": [1, 2]}}`, at(18, 2, 0))
	ev("s9", "signup", `{"plan": "pro"}`, at(18, 10, 0))
	ev("s9", "purchase", `{"price": 1.5}`, at(18, 11, 0)) // "1.5" is not "1.50"

	chLoadSiteFixture(t, c, chRawConn(t), siteID)

	pageFunnel := []database.FunnelStep{
		{Value: "/", Type: "exact"},
		{Value: "pricing-50%_off", Type: "contains"},
		{Value: "^/checkout/(done|ok)$", Type: "regex"},
	}
	revisit := []database.FunnelStep{{Value: "/", Type: "exact"}, {Value: "/about", Type: "exact"}, {Value: "/", Type: "exact"}}
	eventFunnel := []database.FunnelStep{
		{Category: "event", Value: "signup", PropertyFilters: []database.StepPropertyFilter{
			{Key: "plan", Operator: "is", Value: "pro"}, {Key: "source", Operator: "contains", Value: "news"}}},
		{Category: "event", Value: "purchase", PropertyFilters: []database.StepPropertyFilter{
			{Key: "amount", Operator: "is_not", Value: "0"}, {Key: "coupon", Operator: "not_contains", Value: "free"}}},
	}
	exactText := []database.FunnelStep{
		{Category: "event", Value: "signup", PropertyFilters: []database.StepPropertyFilter{
			{Key: "plan", Operator: "is", Value: "pro"}, {Key: "ref", Operator: "is_not", Value: ""}}},
		{Category: "event", Value: "purchase", PropertyFilters: []database.StepPropertyFilter{{Key: "price", Operator: "is", Value: "1.50"}}},
		{Category: "event", Value: "refund", PropertyFilters: []database.StepPropertyFilter{{Key: "meta", Operator: "is", Value: `{"x": [1, 2]}`}}},
	}
	// portable is the page funnel without its regex step (the routing tests predate regex steps
	// routing; the regex cases below prove that a funnel WITH one routes too).
	portable := []database.FunnelStep{{Value: "/", Type: "exact"}, {Value: "pricing-50%_off", Type: "contains"}}
	return funnelFix{day: d, pageFunnel: pageFunnel, portable: portable, revisit: revisit, eventFunnel: eventFunnel, exactText: exactText}
}

func TestCHFunnelDayStatsEquivalence(t *testing.T) {
	c, siteID := rrSetup(t)
	cc := chClient(t)
	ctx := context.Background()
	fx := funnelFixture(t, c, siteID)
	d, pageFunnel, revisit, eventFunnel, exactText := fx.day, fx.pageFunnel, fx.revisit, fx.eventFunnel, fx.exactText
	dayEnd := d.AddDate(0, 0, 1)
	checkoutDone := []database.DimensionFilter{{Dimension: "page", Operator: "is", Values: []string{"/checkout/done"}}}
	cases := []struct {
		label   string
		steps   []database.FunnelStep
		filters []database.DimensionFilter
	}{
		{"page funnel", pageFunnel, nil},
		{"revisit funnel", revisit, nil},
		{"event funnel with property filters", eventFunnel, nil},
		{"event funnel on exact JSON text", exactText, nil},
		{"page funnel, country filter", pageFunnel, []database.DimensionFilter{{Dimension: "country", Operator: "is", Values: []string{"BE"}}}},
		// A page filter keeps whole visits: the visits that saw /checkout/done, every step matched inside them.
		// Applied to the rows, it left no / row and every step read 0 (the loop's own check below catches that).
		{"page funnel, page filter on its last step", pageFunnel, checkoutDone},
	}
	for _, tc := range cases {
		pg, err := database.FunnelDayStatsForTest(c, ctx, siteID, tc.steps, d, dayEnd, tc.filters)
		if err != nil {
			t.Fatalf("%s: Postgres: %v", tc.label, err)
		}
		var where string
		var args []any
		if len(tc.filters) > 0 {
			w, a, _, cerr := chfilter.Compile(tc.filters, rrTZ)
			if cerr != nil {
				t.Fatalf("%s: chfilter.Compile: %v", tc.label, cerr)
			}
			where, args = w, a
		}
		ch, err := cc.FunnelDayStatsCH(ctx, siteID, tc.steps, d, dayEnd, where, args, "", nil, nil, time.Now(), time.Second)
		if err != nil {
			t.Fatalf("%s: ClickHouse: %v", tc.label, err)
		}
		assertFunnelDayEqual(t, tc.label, pg, ch)
		if pg.Reached[0] == 0 || pg.Reached[len(pg.Reached)-1] == 0 {
			t.Errorf("%s: fixture reaches %v — the first and last steps must both be exercised", tc.label, pg.Reached)
		}
	}

	// Fixture sanity on the page funnel: the edges are present (entries pa, pb, pc, pd, pf, ph and the two revisit sessions; step 2
	// pa, pc, pd, pf; step 3 pa only).
	pg, _ := database.FunnelDayStatsForTest(c, ctx, siteID, pageFunnel, d, dayEnd, nil)
	if want := []int{8, 4, 1}; pg.Reached[0] != want[0] || pg.Reached[1] != want[1] || pg.Reached[2] != want[2] {
		t.Errorf("fixture: page funnel reached %v, want %v", pg.Reached, want)
	}
	// Under the page filter: pa and pf saw /checkout/done in the scan (pf's comes 26 h + 1 s after its entry, too late
	// for the step, but inside the window), so both enter and reach step 2, and pa alone completes.
	pg, _ = database.FunnelDayStatsForTest(c, ctx, siteID, pageFunnel, d, dayEnd, checkoutDone)
	if want := []int{2, 2, 1}; pg.Reached[0] != want[0] || pg.Reached[1] != want[1] || pg.Reached[2] != want[2] {
		t.Errorf("page funnel under page is /checkout/done reached %v, want %v (whole visits)", pg.Reached, want)
	}
}

// TestCHFunnelReadsThroughRouterEqualPostgres proves the seam (plan §9.3): with CH_READ_FUNNELS on
// and the ClickHouse arm installed, the funnel reads route their live scans to ClickHouse — the
// per-day path (a day-aligned preview), the whole-range path (a sub-day preview) and the filtered
// whole-range path (a saved funnel with a country filter) — and return what Postgres returns.
// The router's own counter proves ClickHouse served (a silent fallback would compare equal too).
func TestCHFunnelReadsThroughRouterEqualPostgres(t *testing.T) {
	c, siteID := rrSetup(t)
	cc := chClient(t)
	fx := funnelFixture(t, c, siteID)
	saved, err := c.CreateFunnel(dbtesting.FixtureCtx(context.Background()), siteID, "router-equivalence", "", fx.portable)
	if err != nil {
		t.Fatalf("CreateFunnel: %v", err)
	}

	// The router serves ClickHouse only while the client reports Available() (true after the
	// first successful probe or query), exactly as in production.
	cc.StartAvailabilityProbe(25*time.Millisecond, 2*time.Second)
	for deadline := time.Now().Add(5 * time.Second); !cc.Available() && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if !cc.Available() {
		t.Fatal("setup: chdash.Client never became Available()")
	}
	database.SetFunnelCHArms(cc.FunnelCHArms(30*time.Second, 2*time.Second))
	database.SetCHReadModeResolver(chread.NewClient(chread.Config{Client: cc, Surfaces: map[string]config.CHReadMode{database.CHFunnelsSurface: config.CHReadOn}}))
	t.Cleanup(func() { database.SetFunnelCHArms(nil); database.SetCHReadModeResolver(nil) })
	tagged := analytics.WithSurface(context.Background(), database.CHFunnelsSurface)

	dayEnd := fx.day.AddDate(0, 0, 1).Add(-time.Microsecond)
	country := []database.DimensionFilter{{Dimension: "country", Operator: "is", Values: []string{"BE"}}}
	type read func(ctx context.Context) (*database.FunnelStats, error)
	cases := []struct {
		label string
		run   read
	}{
		{"preview, whole day (per-day path)", func(ctx context.Context) (*database.FunnelStats, error) {
			return c.PreviewFunnelStats(ctx, siteID, fx.portable, fx.day, dayEnd)
		}},
		{"preview, sub-day range (whole-range path)", func(ctx context.Context) (*database.FunnelStats, error) {
			return c.PreviewFunnelStats(ctx, siteID, fx.revisit, fx.day.Add(8*time.Hour), fx.day.Add(20*time.Hour))
		}},
		{"saved funnel, country filter (filtered whole-range path)", func(ctx context.Context) (*database.FunnelStats, error) {
			return c.GetFunnelStats(ctx, saved.ID, siteID, fx.day, dayEnd, database.PageFilters{Dimensions: country})
		}},
		// A page filter on the second step's page keeps the visits that saw it (pb, pd, pf), every step matched
		// inside them, exit pages included. On the rows it entered nobody, which the loop's own check catches.
		{"saved funnel, page filter on its second step (whole visits)", func(ctx context.Context) (*database.FunnelStats, error) {
			return c.GetFunnelStats(ctx, saved.ID, siteID, fx.day, dayEnd, database.PageFilters{Dimensions: []database.DimensionFilter{
				{Dimension: "page", Operator: "is", Values: []string{"/pricing-50%_off"}}}})
		}},
	}
	for _, tc := range cases {
		pg, err := tc.run(context.Background())
		if err != nil {
			t.Fatalf("%s: Postgres: %v", tc.label, err)
		}
		before := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(database.CHFunnelsSurface, "clickhouse", "ok"))
		ch, err := tc.run(tagged)
		if err != nil {
			t.Fatalf("%s: routed: %v", tc.label, err)
		}
		if after := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(database.CHFunnelsSurface, "clickhouse", "ok")); after <= before {
			t.Fatalf("%s: no read was served by ClickHouse (router counter did not rise)", tc.label)
		}
		if pg.Steps[0].Visitors == 0 {
			t.Fatalf("%s: fixture enters nobody", tc.label)
		}
		// convert_times (one funnel's stats, R156) is binned from the raw samples: the ClickHouse reads keep them and
		// the Postgres whole-range query does not (it takes its medians in SQL), so the field is checked against the
		// read's own numbers instead of against Postgres: no more times than completions, its median the read's.
		if ct := ch.ConvertTimes; ct != nil {
			done := ch.Steps[len(ch.Steps)-1].Visitors
			if ct.Count < 2 || ct.Count > done || ch.MedianConvertSeconds == nil || math.Abs(ct.P50-*ch.MedianConvertSeconds) > 1e-9 {
				t.Errorf("%s: convert_times %+v disagrees with the read (completed %d, median %v)", tc.label, ct, done, ch.MedianConvertSeconds)
			}
		}
		pg.ConvertTimes, ch.ConvertTimes = nil, nil
		assertJSONClose(t, tc.label, pg, ch)
	}

	// A funnel with a regex step routes like any other (RE2 semantics, funnels_ch_seam.go): the
	// tagged read is served by ClickHouse — the router counter rises — and equals Postgres, whose
	// ARE engine means the same thing for this pattern.
	before := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(database.CHFunnelsSurface, "clickhouse", "ok"))
	pgRe, err := c.PreviewFunnelStats(context.Background(), siteID, fx.pageFunnel, fx.day, dayEnd)
	if err != nil {
		t.Fatalf("regex funnel: Postgres: %v", err)
	}
	chRe, err := c.PreviewFunnelStats(tagged, siteID, fx.pageFunnel, fx.day, dayEnd)
	if err != nil {
		t.Fatalf("regex funnel: tagged: %v", err)
	}
	if after := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(database.CHFunnelsSurface, "clickhouse", "ok")); after <= before {
		t.Fatalf("regex funnel: not served by ClickHouse (router counter did not rise)")
	}
	if pgRe.Steps[len(pgRe.Steps)-1].Visitors == 0 {
		t.Fatal("fixture: nobody reaches the regex step — the comparison proves nothing")
	}
	assertJSONClose(t, "regex funnel", pgRe, chRe)
}

// assertJSONClose compares two values through their JSON form: equal structure and strings,
// numbers within 1e-9 relative (medians interpolate over float samples summed in a different order).
func assertJSONClose(t *testing.T, label string, a, b any) {
	t.Helper()
	var x, y any
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	_ = json.Unmarshal(ja, &x)
	_ = json.Unmarshal(jb, &y)
	var walk func(path string, p, q any)
	walk = func(path string, p, q any) {
		switch pv := p.(type) {
		case map[string]any:
			qv, ok := q.(map[string]any)
			if !ok || len(pv) != len(qv) {
				t.Errorf("%s %s: pg %v, ch %v", label, path, p, q)
				return
			}
			for k := range pv {
				walk(path+"."+k, pv[k], qv[k])
			}
		case []any:
			qv, ok := q.([]any)
			if !ok || len(pv) != len(qv) {
				t.Errorf("%s %s: pg %v, ch %v", label, path, p, q)
				return
			}
			for i := range pv {
				walk(fmt.Sprintf("%s[%d]", path, i), pv[i], qv[i])
			}
		case float64:
			qv, ok := q.(float64)
			if !ok || math.Abs(pv-qv) > 1e-9*math.Max(1, math.Abs(pv)) {
				t.Errorf("%s %s: pg %v, ch %v", label, path, p, q)
			}
		default:
			if p != q {
				t.Errorf("%s %s: pg %v, ch %v", label, path, p, q)
			}
		}
	}
	walk("", x, y)
}

// TestCHFunnelExitPagesEquivalence: the funnel exit-pages twin returns what getExitPagesForStep
// returns, for every dropping step of the page funnel, the event funnel, and a filtered view. The
// fixture's exit paths are fewer than ten, so Postgres's missing tie-break never reaches the
// cut; the lists are compared as sets of (path, visitors).
func TestCHFunnelExitPagesEquivalence(t *testing.T) {
	c, siteID := rrSetup(t)
	cc := chClient(t)
	ctx := context.Background()
	fx := funnelFixture(t, c, siteID)
	to := fx.day.AddDate(0, 0, 1).Add(-time.Microsecond)
	country := []database.DimensionFilter{{Dimension: "country", Operator: "is", Values: []string{"BE"}}}

	norm := func(ps []database.ExitPage) []string {
		out := make([]string, len(ps))
		for i, p := range ps {
			out[i] = fmt.Sprintf("%s=%d", p.Path, p.Visitors)
		}
		sort.Strings(out)
		return out
	}
	nonEmpty := 0
	for _, tc := range []struct {
		label   string
		steps   []database.FunnelStep
		stepIdx int
		filters []database.DimensionFilter
	}{
		{"page funnel, drop after step 1", fx.pageFunnel, 0, nil},
		{"page funnel, drop after step 2", fx.pageFunnel, 1, nil},
		{"event funnel, drop after step 1", fx.eventFunnel, 0, nil},
		{"page funnel, drop after step 1, country filter", fx.pageFunnel, 0, country},
	} {
		pg, err := database.ExitPagesForStepForTest(c, ctx, siteID, tc.steps, fx.day, to, tc.filters, tc.stepIdx)
		if err != nil {
			t.Fatalf("%s: Postgres: %v", tc.label, err)
		}
		var where string
		var args []any
		if len(tc.filters) > 0 {
			w, a, _, cerr := chfilter.Compile(tc.filters, "")
			if cerr != nil {
				t.Fatalf("%s: chfilter.Compile: %v", tc.label, cerr)
			}
			where, args = w, a
		}
		ch, err := cc.FunnelExitPagesCH(ctx, siteID, tc.steps, fx.day, to, tc.stepIdx, where, args, "", nil, nil, time.Now(), time.Second)
		if err != nil {
			t.Fatalf("%s: ClickHouse: %v", tc.label, err)
		}
		if a, b := norm(pg), norm(ch); fmt.Sprint(a) != fmt.Sprint(b) {
			t.Errorf("%s: pg %v, ch %v", tc.label, a, b)
		}
		if len(pg) > 0 {
			nonEmpty++
		}
	}
	if nonEmpty < 2 {
		t.Errorf("fixture: only %d of the cases produced exit pages — the comparison proves too little", nonEmpty)
	}
}

// TestCHFunnelBreakdownThroughRouterEqualPostgres: GetFunnelBreakdown routed to ClickHouse returns
// what Postgres returns — per entry-dimension value, entrants, visitors reaching the target step,
// conversion, every value a row (no floor since D8, 21-10-2026) and the top-20 order — for raw-column dimensions and the computed
// channel, at a middle and the last step. The router counter proves ClickHouse served.
func TestCHFunnelBreakdownThroughRouterEqualPostgres(t *testing.T) {
	c, siteID := rrSetup(t)
	cc := chClient(t)
	fx := funnelFixture(t, c, siteID)
	page, err := c.CreateFunnel(dbtesting.FixtureCtx(context.Background()), siteID, "breakdown-page", "", fx.portable)
	if err != nil {
		t.Fatalf("CreateFunnel: %v", err)
	}
	cc.StartAvailabilityProbe(25*time.Millisecond, 2*time.Second)
	for deadline := time.Now().Add(5 * time.Second); !cc.Available() && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if !cc.Available() {
		t.Fatal("setup: chdash.Client never became Available()")
	}
	database.SetFunnelCHArms(cc.FunnelCHArms(30*time.Second, 2*time.Second))
	database.SetCHReadModeResolver(chread.NewClient(chread.Config{Client: cc, Surfaces: map[string]config.CHReadMode{database.CHFunnelsSurface: config.CHReadOn}}))
	t.Cleanup(func() { database.SetFunnelCHArms(nil); database.SetCHReadModeResolver(nil) })
	tagged := analytics.WithSurface(context.Background(), database.CHFunnelsSurface)
	to := fx.day.AddDate(0, 0, 1).Add(-time.Microsecond)

	rows := 0
	for _, tc := range []struct {
		dimension string
		step      int
	}{{"country", 0}, {"country", 1}, {"page", 1}, {"channel", 1}, {"device", 1}} {
		label := fmt.Sprintf("%s at step %d", tc.dimension, tc.step+1)
		pg, err := c.GetFunnelBreakdown(context.Background(), page.ID, siteID, tc.step, tc.dimension, fx.day, to, database.PageFilters{})
		if err != nil {
			t.Fatalf("%s: Postgres: %v", label, err)
		}
		before := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(database.CHFunnelsSurface, "clickhouse", "ok"))
		ch, err := c.GetFunnelBreakdown(tagged, page.ID, siteID, tc.step, tc.dimension, fx.day, to, database.PageFilters{})
		if err != nil {
			t.Fatalf("%s: routed: %v", label, err)
		}
		if after := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(database.CHFunnelsSurface, "clickhouse", "ok")); after <= before {
			t.Fatalf("%s: not served by ClickHouse (router counter did not rise)", label)
		}
		assertJSONClose(t, label, pg, ch)
		rows += len(pg.Entries)
	}
	if rows == 0 {
		t.Fatal("fixture: every breakdown came back empty — the comparison proves nothing")
	}

	// The regex page funnel routes too (RE2 semantics, funnels_ch_seam.go), and equals Postgres.
	reFunnel, err := c.CreateFunnel(dbtesting.FixtureCtx(context.Background()), siteID, "breakdown-regex", "", fx.pageFunnel)
	if err != nil {
		t.Fatalf("CreateFunnel: %v", err)
	}
	pgRe, err := c.GetFunnelBreakdown(context.Background(), reFunnel.ID, siteID, 2, "country", fx.day, to, database.PageFilters{})
	if err != nil {
		t.Fatalf("regex funnel breakdown: Postgres: %v", err)
	}
	before := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(database.CHFunnelsSurface, "clickhouse", "ok"))
	chRe, err := c.GetFunnelBreakdown(tagged, reFunnel.ID, siteID, 2, "country", fx.day, to, database.PageFilters{})
	if err != nil {
		t.Fatalf("regex funnel breakdown: %v", err)
	}
	if after := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(database.CHFunnelsSurface, "clickhouse", "ok")); after <= before {
		t.Errorf("regex funnel breakdown not served by ClickHouse (router counter did not rise)")
	}
	assertJSONClose(t, "regex funnel breakdown", pgRe, chRe)
}

// TestCHFunnelTrendsRawPathThroughRouterEqualPostgres: GetFunnelTrends' raw path (a filtered range,
// a sub-day range) routed to ClickHouse returns what Postgres returns — entered and completed per
// site-local entry date, folded into the same buckets. The router counter proves ClickHouse served.
func TestCHFunnelTrendsRawPathThroughRouterEqualPostgres(t *testing.T) {
	c, siteID := rrSetup(t)
	cc := chClient(t)
	fx := funnelFixture(t, c, siteID)
	saved, err := c.CreateFunnel(dbtesting.FixtureCtx(context.Background()), siteID, "trends-raw", "", fx.portable)
	if err != nil {
		t.Fatalf("CreateFunnel: %v", err)
	}
	cc.StartAvailabilityProbe(25*time.Millisecond, 2*time.Second)
	for deadline := time.Now().Add(5 * time.Second); !cc.Available() && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	if !cc.Available() {
		t.Fatal("setup: chdash.Client never became Available()")
	}
	database.SetFunnelCHArms(cc.FunnelCHArms(30*time.Second, 2*time.Second))
	database.SetCHReadModeResolver(chread.NewClient(chread.Config{Client: cc, Surfaces: map[string]config.CHReadMode{database.CHFunnelsSurface: config.CHReadOn}}))
	t.Cleanup(func() { database.SetFunnelCHArms(nil); database.SetCHReadModeResolver(nil) })
	tagged := analytics.WithSurface(context.Background(), database.CHFunnelsSurface)
	country := []database.DimensionFilter{{Dimension: "country", Operator: "is", Values: []string{"BE"}}}

	entered := 0
	for _, tc := range []struct {
		label    string
		from, to time.Time
		filters  []database.DimensionFilter
	}{
		{"two days, country filter", fx.day, fx.day.AddDate(0, 0, 2).Add(-time.Microsecond), country},
		{"sub-day range", fx.day.Add(8 * time.Hour), fx.day.Add(20 * time.Hour), nil},
	} {
		pg, err := c.GetFunnelTrends(context.Background(), saved.ID, siteID, tc.from, tc.to, "day", database.PageFilters{Dimensions: tc.filters})
		if err != nil {
			t.Fatalf("%s: Postgres: %v", tc.label, err)
		}
		before := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(database.CHFunnelsSurface, "clickhouse", "ok"))
		ch, err := c.GetFunnelTrends(tagged, saved.ID, siteID, tc.from, tc.to, "day", database.PageFilters{Dimensions: tc.filters})
		if err != nil {
			t.Fatalf("%s: routed: %v", tc.label, err)
		}
		if after := testutil.ToFloat64(metrics.AnalyticsReadTotal.WithLabelValues(database.CHFunnelsSurface, "clickhouse", "ok")); after <= before {
			t.Fatalf("%s: not served by ClickHouse (router counter did not rise)", tc.label)
		}
		assertJSONClose(t, tc.label, pg, ch)
		for _, n := range pg.Entered {
			entered += n
		}
	}
	if entered == 0 {
		t.Fatal("fixture: no entries in either trend — the comparison proves nothing")
	}
}
