package database_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/database/dbtesting"
)

// * GetEventPropertyStats is the export's event-properties table (PULSE-132): every custom
// * event's property values in one aggregate. It must count exactly what GetGoalCounts counts —
// * custom events only, never a convicted or excluded row, people deduplicated on the
// * session-grouped visitor key — honour the dashboard filters, keep a JSON null as a null,
// * and survive a properties value that is not an object.
func TestEventPropertyStatsAggregateEveryCustomEvent(t *testing.T) {
	c := dbtesting.OpenDB(t)
	ctx := context.Background()

	org := dbtesting.SeedOrg(t, c)
	site := dbtesting.SeedSite(t, c, org)
	for _, m := range []int{-1, 0} {
		if _, err := c.DB().Exec(`SELECT create_monthly_partition($1)`, m); err != nil {
			t.Fatalf("create partition %d: %v", m, err)
		}
	}
	t.Cleanup(func() { _, _ = c.DB().Exec(`DELETE FROM events WHERE site_id = $1`, site.ID) })

	when := time.Now().UTC().Add(-2 * 24 * time.Hour)
	n := 0
	insert := func(session, event, props string, browser string, visitorID any, at time.Time) string {
		t.Helper()
		n++
		id := uuid.New().String()
		if _, err := c.DB().Exec(`
			INSERT INTO events (id, site_id, session_id, event_name, path, device_type, browser, timestamp, properties, visitor_id)
			VALUES ($1, $2, $3, $4, '/', 'desktop', $5, $6, $7::jsonb, $8)`,
			id, site.ID, session, event, browser, at.Add(time.Duration(n)*time.Minute), props, visitorID); err != nil {
			t.Fatalf("insert event: %v", err)
		}
		return id
	}
	sess := func(tag string) string { return (tag + "-" + uuid.New().String())[:32] }

	// Counted.
	a := sess("a")
	insert(a, "signup", `{"plan":"pro","source":"ad"}`, "Chrome", nil, when)
	insert(a, "signup", `{"plan":"pro","source":"ad"}`, "Chrome", nil, when)
	insert(sess("b"), "signup", `{"plan":"pro"}`, "Chrome", nil, when)
	insert(sess("c"), "signup", `{"plan":null}`, "Chrome", nil, when)
	insert(sess("d"), "download", `{"file":"=cmd.xlsx"}`, "Firefox", nil, when)
	// Two sessions of ONE person (same monthly visitor id): two events, one visitor.
	insert(sess("e"), "signup", `{"plan":"team"}`, "Chrome", "visitor-one", when)
	insert(sess("f"), "signup", `{"plan":"team"}`, "Chrome", "visitor-one", when)

	// Not counted.
	insert(sess("pv"), "pageview", `{"plan":"pageview-props"}`, "Chrome", nil, when)
	insert(sess("old"), "signup", `{"plan":"out-of-range"}`, "Chrome", nil, when.Add(-10*24*time.Hour))
	insert(sess("arr"), "signup", `["not","an","object"]`, "Chrome", nil, when)
	excluded := sess("excl")
	insert(excluded, "signup", `{"plan":"excluded"}`, "Chrome", nil, when)
	if _, err := c.DB().Exec(`UPDATE events SET excluded = true WHERE site_id = $1 AND session_id = $2`, site.ID, excluded); err != nil {
		t.Fatal(err)
	}
	convicted := sess("conv")
	insert(convicted, "signup", `{"plan":"convicted"}`, "Chrome", nil, when)
	verdict := previousVerdict(t, c, site.ID)
	if _, err := c.DB().Exec(`UPDATE events SET cerberus_verdict_id = $3 WHERE site_id = $1 AND session_id = $2`, site.ID, convicted, verdict); err != nil {
		t.Fatal(err)
	}

	start := time.Now().UTC().AddDate(0, 0, -7)
	end := time.Now().UTC()
	render := func(rows []*database.EventPropertyStat) []string {
		out := make([]string, len(rows))
		for i, r := range rows {
			value := "<null>"
			if r.Value != nil {
				value = *r.Value
			}
			out[i] = fmt.Sprintf("%s|%s|%s|%d|%d", r.EventName, r.Property, value, r.Count, r.Visitors)
		}
		return out
	}
	check := func(label string, got []*database.EventPropertyStat, want ...string) {
		t.Helper()
		g := render(got)
		if fmt.Sprint(g) != fmt.Sprint(want) {
			t.Errorf("%s:\n got  %v\n want %v", label, g, want)
		}
	}

	all, err := c.GetEventPropertyStats(ctx, site.ID, start, end, 100, nil)
	if err != nil {
		t.Fatalf("GetEventPropertyStats: %v", err)
	}
	// Ranked by count, then visitors, then event, property and value — a stable order.
	check("unfiltered", all,
		"signup|plan|pro|3|2",
		"signup|plan|team|2|1",
		"signup|source|ad|2|1",
		"download|file|=cmd.xlsx|1|1",
		"signup|plan|<null>|1|1",
	)

	firefox, err := c.GetEventPropertyStats(ctx, site.ID, start, end, 100,
		[]database.DimensionFilter{{Dimension: "browser", Operator: "is", Values: []string{"Firefox"}}})
	if err != nil {
		t.Fatal(err)
	}
	check("browser is Firefox", firefox, "download|file|=cmd.xlsx|1|1")

	downloads, err := c.GetEventPropertyStats(ctx, site.ID, start, end, 100,
		[]database.DimensionFilter{{Dimension: "event_name", Operator: "is", Values: []string{"download"}}})
	if err != nil {
		t.Fatal(err)
	}
	check("event_name is download", downloads, "download|file|=cmd.xlsx|1|1")

	top2, err := c.GetEventPropertyStats(ctx, site.ID, start, end, 2, nil)
	if err != nil {
		t.Fatal(err)
	}
	check("limit 2", top2, "signup|plan|pro|3|2", "signup|plan|team|2|1")

	// Agreement with the events table's source: GetGoalCounts counts the same signups.
	counts, err := c.GetGoalCounts(ctx, site.ID, start, end, 100, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range counts {
		if g.EventName == "signup" && g.Count != 7 {
			t.Errorf("GetGoalCounts signup = %d, want 7 (the six counted events above plus the non-object row, which fires but carries no property)", g.Count)
		}
	}

	empty, err := c.GetEventPropertyStats(ctx, site.ID, start.AddDate(-1, 0, 0), start.AddDate(-1, 0, 1), 100, nil)
	if err != nil {
		t.Fatal(err)
	}
	if empty == nil || len(empty) != 0 {
		t.Errorf("an empty range = %v, want a non-nil empty slice", empty)
	}
}
