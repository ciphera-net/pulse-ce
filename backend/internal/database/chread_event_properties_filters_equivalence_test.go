package database_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/analytics/chfilter"
	"github.com/ciphera/pulse-backend/internal/database"
)

// ══════════════════════════════════════════════════════════════════════════════════════════════
// The page's filters in the two event-property reads (15-11-2026).
// ══════════════════════════════════════════════════════════════════════════════════════════════
//
// GetEventPropertyKeysCH/GetEventPropertyValuesCH and their Postgres leaves took no filter until
// this change: under a filter the dashboard listed an event with its filtered count (the goals
// card reads the event rows that match the page's filters), and the event's properties, opened
// under it, were the whole site's. Both reads now take the same filter list and apply it to the
// same rows.
//
// Three suites, each answering a different question about ONE fixture
// (chreadPropSeedFilterFixture):
//
//   - ...EquivalenceUnderFilters: ClickHouse answers what the Postgres leaf answers, filter by
//     filter. RunCHReadEquivalence's own contract, on the filtered statements.
//   - ...FiltersChangeTheAnswer: every filter of the table changes the answer on this fixture.
//     Without it the equivalence suites could pass with BOTH engines ignoring the filter, which
//     is exactly the state this change leaves behind.
//   - ...AddUpToTheGoalsCardCount: the rule the change exists for. A property every event of a
//     name carries adds up to that event's count on the goals card (GetGoalCounts), under every
//     filter list, on both engines.

// chreadPropSeedEventOn is chreadPropSeedEvent with the two columns the filter cases vary: the
// page the event fired on and the device it fired from.
func chreadPropSeedEventOn(t *testing.T, c *database.Client, siteID, eventName, sessionID string, ts time.Time, propsJSON, path, device string) string {
	t.Helper()
	id := uuid.New().String()
	_, err := c.DB().Exec(`
		INSERT INTO events (id, site_id, session_id, event_name, path, device_type, timestamp, excluded, properties)
		VALUES ($1, $2, $3, $4, $5, $6, $7, false, $8::jsonb)
	`, id, siteID, sessionID, eventName, path, device, ts, propsJSON)
	if err != nil {
		t.Fatalf("chreadPropSeedEventOn: %v", err)
	}
	return id
}

var chreadPropFilterDay = bruDate(2026, time.November, 3)

// chreadPropSeedFilterFixture: six signups, every one carrying `plan`, spread over three devices
// and two pages so that every filter in chreadPropFilterCases keeps a different, non-empty part
// (except the one that is meant to keep nothing). `m` and `d` are carried by the phone and the
// desktop rows only, so the KEYS answer changes under a device filter too, not only its counts.
// The purchase is another event on a phone: a read that forgot its event name would count it.
//
//	device   page      plan   extra
//	mobile   /pricing  pro    m
//	mobile   /pricing  pro    m
//	mobile   /pricing  team   m
//	desktop  /         free   d
//	desktop  /         free   d
//	tablet   /pricing  pro
func chreadPropSeedFilterFixture(t *testing.T, c *database.Client, siteID string) {
	t.Helper()
	day := chreadPropFilterDay
	rows := []struct{ device, path, props string }{
		{"mobile", "/pricing", `{"plan":"pro","m":"1"}`},
		{"mobile", "/pricing", `{"plan":"pro","m":"1"}`},
		{"mobile", "/pricing", `{"plan":"team","m":"1"}`},
		{"desktop", "/", `{"plan":"free","d":"1"}`},
		{"desktop", "/", `{"plan":"free","d":"1"}`},
		{"tablet", "/pricing", `{"plan":"pro"}`},
	}
	for i, r := range rows {
		chreadPropSeedEventOn(t, c, siteID, "signup", fmt.Sprintf("filter-signup-%d", i), day.Add(time.Duration(i+1)*time.Hour), r.props, r.path, r.device)
	}
	chreadPropSeedEventOn(t, c, siteID, "purchase", "filter-purchase-0", day.Add(9*time.Hour), `{"plan":"pro","zzz":"1"}`, "/checkout", "mobile")
}

type chreadPropFilterCase struct {
	name    string
	filters []database.DimensionFilter
	// signups is how many of the fixture's six signups the filters keep: what the goals card
	// must read, and what the `plan` values must add up to.
	signups int
}

func chreadPropFilterCases() []chreadPropFilterCase {
	f := func(dimension, operator string, values ...string) database.DimensionFilter {
		return database.DimensionFilter{Dimension: dimension, Operator: operator, Values: values}
	}
	return []chreadPropFilterCase{
		{"DeviceIs", []database.DimensionFilter{f("device", "is", "mobile")}, 3},
		{"DeviceIsNot", []database.DimensionFilter{f("device", "is_not", "mobile")}, 3},
		{"PageContains", []database.DimensionFilter{f("page", "contains", "pric")}, 4},
		{"PageDoesNotContain", []database.DimensionFilter{f("page", "not_contains", "pric")}, 2},
		{"TwoFiltersAreBothApplied", []database.DimensionFilter{f("page", "is", "/pricing"), f("device", "is_not", "tablet")}, 3},
		{"TwoValuesInOneFilterAreEither", []database.DimensionFilter{f("device", "is", "desktop", "tablet")}, 3},
		{"NothingMatches", []database.DimensionFilter{f("device", "is", "watch")}, 0},
	}
}

// chreadPropCompile renders filters the way a request does: chfilter.Compile's row predicate and
// its arguments, which the ClickHouse methods bind under their own parameter names.
func chreadPropCompile(t *testing.T, filters []database.DimensionFilter) (string, []any) {
	t.Helper()
	where, args, _, err := chfilter.Compile(filters, "")
	if err != nil {
		t.Fatalf("chfilter.Compile(%+v): %v", filters, err)
	}
	return where, args
}

func chreadPropFilterRange() (time.Time, time.Time) {
	day := chreadPropFilterDay
	return day, bruDate(day.Year(), day.Month(), day.Day()+1).Add(-time.Microsecond)
}

func TestCHEventPropertyKeysEquivalenceUnderFilters(t *testing.T) {
	start, end := chreadPropFilterRange()
	var cases []CHReadEquivalenceCase[[]*database.EventPropertyKey]
	for _, fc := range chreadPropFilterCases() {
		fc := fc
		cases = append(cases, CHReadEquivalenceCase[[]*database.EventPropertyKey]{
			Name: fc.name,
			Seed: chreadPropSeedFilterFixture,
			BuildPG: func(t *testing.T, ctx context.Context, c *database.Client, siteID string) []*database.EventPropertyKey {
				keys, err := c.GetEventPropertyKeys(ctx, siteID, "signup", start, end, fc.filters)
				if err != nil {
					t.Fatalf("GetEventPropertyKeys: %v", err)
				}
				return keys
			},
			BuildCH: func(t *testing.T, ctx context.Context, cc *chdash.Client, siteID string) []*database.EventPropertyKey {
				where, args := chreadPropCompile(t, fc.filters)
				keys, err := cc.GetEventPropertyKeysCH(ctx, siteID, "signup", start, end, where, args, nil, time.Now(), time.Second)
				if err != nil {
					t.Fatalf("GetEventPropertyKeysCH: %v", err)
				}
				return keys
			},
		})
	}
	RunCHReadEquivalence(t, cases)
}

func TestCHEventPropertyValuesEquivalenceUnderFilters(t *testing.T) {
	start, end := chreadPropFilterRange()
	var cases []CHReadEquivalenceCase[[]*database.EventPropertyValue]
	for _, fc := range chreadPropFilterCases() {
		fc := fc
		cases = append(cases, CHReadEquivalenceCase[[]*database.EventPropertyValue]{
			Name: fc.name,
			Seed: chreadPropSeedFilterFixture,
			BuildPG: func(t *testing.T, ctx context.Context, c *database.Client, siteID string) []*database.EventPropertyValue {
				values, err := c.GetEventPropertyValues(ctx, siteID, "signup", "plan", start, end, 20, fc.filters)
				if err != nil {
					t.Fatalf("GetEventPropertyValues: %v", err)
				}
				return values
			},
			BuildCH: func(t *testing.T, ctx context.Context, cc *chdash.Client, siteID string) []*database.EventPropertyValue {
				where, args := chreadPropCompile(t, fc.filters)
				values, err := cc.GetEventPropertyValuesCH(ctx, siteID, "signup", "plan", start, end, where, args, nil, time.Now(), time.Second, 20)
				if err != nil {
					t.Fatalf("GetEventPropertyValuesCH: %v", err)
				}
				return values
			},
		})
	}
	RunCHReadEquivalence(t, cases)
}

// TestCHEventPropertyFiltersChangeTheAnswer is the equivalence suites' own non-vacuity proof:
// on this fixture every filter list gives a DIFFERENT answer from no filter, for the keys and
// for the values, on each engine. A statement that dropped its filter would still agree with
// its twin if the twin dropped it too; it cannot pass here.
func TestCHEventPropertyFiltersChangeTheAnswer(t *testing.T) {
	start, end := chreadPropFilterRange()
	c, siteID := rrSetup(t)
	cc := chClient(t)
	ctx := context.Background()
	chreadPropSeedFilterFixture(t, c, siteID)
	chLoadSiteFixture(t, c, chRawConn(t), siteID)

	pgKeys, err := c.GetEventPropertyKeys(ctx, siteID, "signup", start, end, nil)
	if err != nil {
		t.Fatalf("GetEventPropertyKeys: %v", err)
	}
	pgValues, err := c.GetEventPropertyValues(ctx, siteID, "signup", "plan", start, end, 20, nil)
	if err != nil {
		t.Fatalf("GetEventPropertyValues: %v", err)
	}
	chKeys, err := cc.GetEventPropertyKeysCH(ctx, siteID, "signup", start, end, "", nil, nil, time.Now(), time.Second)
	if err != nil {
		t.Fatalf("GetEventPropertyKeysCH: %v", err)
	}
	chValues, err := cc.GetEventPropertyValuesCH(ctx, siteID, "signup", "plan", start, end, "", nil, nil, time.Now(), time.Second, 20)
	if err != nil {
		t.Fatalf("GetEventPropertyValuesCH: %v", err)
	}
	if len(pgKeys) != 3 || len(chKeys) != 3 {
		t.Fatalf("unfiltered keys: postgres %d, clickhouse %d, want 3 (plan, m, d): the fixture is not what the cases assume", len(pgKeys), len(chKeys))
	}

	for _, fc := range chreadPropFilterCases() {
		fc := fc
		t.Run(fc.name, func(t *testing.T) {
			where, args := chreadPropCompile(t, fc.filters)
			keys, err := c.GetEventPropertyKeys(ctx, siteID, "signup", start, end, fc.filters)
			if err != nil {
				t.Fatalf("GetEventPropertyKeys: %v", err)
			}
			if len(database.ShadowDiff(keys, pgKeys)) == 0 {
				t.Errorf("postgres keys under %+v are the unfiltered keys", fc.filters)
			}
			values, err := c.GetEventPropertyValues(ctx, siteID, "signup", "plan", start, end, 20, fc.filters)
			if err != nil {
				t.Fatalf("GetEventPropertyValues: %v", err)
			}
			if len(database.ShadowDiff(values, pgValues)) == 0 {
				t.Errorf("postgres values under %+v are the unfiltered values", fc.filters)
			}
			keysCH, err := cc.GetEventPropertyKeysCH(ctx, siteID, "signup", start, end, where, args, nil, time.Now(), time.Second)
			if err != nil {
				t.Fatalf("GetEventPropertyKeysCH: %v", err)
			}
			if len(database.ShadowDiff(keysCH, chKeys)) == 0 {
				t.Errorf("clickhouse keys under %+v are the unfiltered keys", fc.filters)
			}
			valuesCH, err := cc.GetEventPropertyValuesCH(ctx, siteID, "signup", "plan", start, end, where, args, nil, time.Now(), time.Second, 20)
			if err != nil {
				t.Fatalf("GetEventPropertyValuesCH: %v", err)
			}
			if len(database.ShadowDiff(valuesCH, chValues)) == 0 {
				t.Errorf("clickhouse values under %+v are the unfiltered values", fc.filters)
			}
		})
	}
}

// TestEventPropertyValuesAddUpToTheGoalsCardCountUnderFilters pins the rule itself. The goals
// card's count for an event is GetGoalCounts under the page's filters; every signup of the
// fixture carries `plan`; so the `plan` values, read under the same filters, add up to that
// count, and so does the `plan` key's own count. Measured before the change on a live site:
// 1,217 on the card, 2,019 under it.
func TestEventPropertyValuesAddUpToTheGoalsCardCountUnderFilters(t *testing.T) {
	start, end := chreadPropFilterRange()
	c, siteID := rrSetup(t)
	cc := chClient(t)
	ctx := context.Background()
	chreadPropSeedFilterFixture(t, c, siteID)
	chLoadSiteFixture(t, c, chRawConn(t), siteID)

	cases := append([]chreadPropFilterCase{{name: "NoFilter", signups: 6}}, chreadPropFilterCases()...)
	for _, fc := range cases {
		fc := fc
		t.Run(fc.name, func(t *testing.T) {
			goals, err := c.GetGoalCounts(ctx, siteID, start, end, 100, fc.filters)
			if err != nil {
				t.Fatalf("GetGoalCounts: %v", err)
			}
			card := 0
			for _, g := range goals {
				if g.EventName == "signup" {
					card = g.Count
				}
			}
			if card != fc.signups {
				t.Fatalf("the goals card reads %d for signup, want %d: the fixture is not what the case assumes", card, fc.signups)
			}

			where, args := chreadPropCompile(t, fc.filters)
			pgValues, err := c.GetEventPropertyValues(ctx, siteID, "signup", "plan", start, end, 20, fc.filters)
			if err != nil {
				t.Fatalf("GetEventPropertyValues: %v", err)
			}
			chValues, err := cc.GetEventPropertyValuesCH(ctx, siteID, "signup", "plan", start, end, where, args, nil, time.Now(), time.Second, 20)
			if err != nil {
				t.Fatalf("GetEventPropertyValuesCH: %v", err)
			}
			sum := func(values []*database.EventPropertyValue) (n int) {
				for _, v := range values {
					n += v.Count
				}
				return n
			}
			if sum(pgValues) != card {
				t.Errorf("postgres: plan values add up to %d, the goals card reads %d", sum(pgValues), card)
			}
			if sum(chValues) != card {
				t.Errorf("clickhouse: plan values add up to %d, the goals card reads %d", sum(chValues), card)
			}

			pgKeys, err := c.GetEventPropertyKeys(ctx, siteID, "signup", start, end, fc.filters)
			if err != nil {
				t.Fatalf("GetEventPropertyKeys: %v", err)
			}
			chKeys, err := cc.GetEventPropertyKeysCH(ctx, siteID, "signup", start, end, where, args, nil, time.Now(), time.Second)
			if err != nil {
				t.Fatalf("GetEventPropertyKeysCH: %v", err)
			}
			planCount := func(keys []*database.EventPropertyKey) int {
				for _, k := range keys {
					if k.Key == "plan" {
						return k.Count
					}
				}
				return 0
			}
			if planCount(pgKeys) != card || planCount(chKeys) != card {
				t.Errorf("the plan key counts %d (postgres) and %d (clickhouse) events, the goals card reads %d", planCount(pgKeys), planCount(chKeys), card)
			}
		})
	}
}
