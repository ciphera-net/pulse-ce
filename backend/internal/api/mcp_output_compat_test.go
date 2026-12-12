package api

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/realtime"
	"github.com/google/jsonschema-go/jsonschema"
)

// * mcpPreM4OutputSchemas are the output schemas every MCP client that connected before the imported-
// * history release (PULSE-103, M4) still holds: dumped from tools/list at origin/staging 1e731da1 (the
// * last build before M4) through the real MountMCP chain. Every object in them is
// * additionalProperties: false.
const mcpPreM4OutputSchemas = "testdata/mcp_output_schemas_pre_m4.json"

// TestMCPOutputStaysValidForAClientThatListedBeforeM4 is the regression test for the 26-09-2026
// production break (design §3.5a M4-l): M4 added a top-level `imported` to get_stats and friends, a
// client connected before the deploy validated the new output against its cached, closed schema, and
// rejected it ("data must NOT have additional properties").
//
// For a site without imported history, every tool's structured output must still validate against the
// schema that client holds. The control proves the validator is strict: the same output with one
// added key must fail, or this test could pass by validating nothing.
//
// MUTATION CHECKS: make mcpImported return &p unconditionally, or drop the omitempty on `instrument`,
// and this test goes red.
func TestMCPOutputStaysValidForAClientThatListedBeforeM4(t *testing.T) {
	raw, err := os.ReadFile(mcpPreM4OutputSchemas)
	if err != nil {
		t.Fatal(err)
	}
	var frozen map[string]*jsonschema.Schema
	if err := json.Unmarshal(raw, &frozen); err != nil {
		t.Fatal(err)
	}
	resolved := map[string]*jsonschema.Resolved{}
	for name, s := range frozen {
		rs, err := s.Resolve(nil)
		if err != nil {
			t.Fatalf("%s: resolve the frozen schema: %v", name, err)
		}
		resolved[name] = rs
	}

	env := newMCPEnv(t)
	// * Real days and rows, or a per-day or per-row key has nothing to be validated on (the harness's
	// * series is empty until a test fills it — which is how a first draft of this test let an
	// * always-present day `instrument` pass).
	br := 40.0
	env.store.daily = []*database.DailyStat{
		{Date: time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC), Visitors: 12, Pageviews: 24, BounceRate: &br},
		{Date: time.Date(2026, 9, 2, 0, 0, 0, 0, time.UTC), Visitors: 3, Pageviews: 6, BounceRate: &br},
		{Date: time.Date(2026, 9, 3, 0, 0, 0, 0, time.UTC), Visitors: 0, Pageviews: 0},
	}
	// * A small filtered slice and a small page are what D8 changed (21-10-2026: nothing is withheld,
	// * so they come back as numbers), so they are what this validates against the frozen schemas. A
	// * store answering nothing is a tool error now, which validates nothing.
	env.store.stats = &database.Stats{Visitors: 3, Pageviews: 9}
	env.rt.count = 8
	env.rt.pages = []realtime.PageVisitors{{Path: "/", Visitors: 6}, {Path: "/small", Visitors: 2}}
	s := env.session(t)
	calls := []struct {
		tool string
		args map[string]any
	}{
		{"list_sites", map[string]any{}},
		{"get_stats", map[string]any{"site_id": testSiteA, "period": "7d"}},
		{"get_stats", map[string]any{"site_id": testSiteA, "period": "30d", "filters": []string{"country==DE"}}},
		{"get_daily_series", map[string]any{"site_id": testSiteA, "period": "7d"}},
		{"get_breakdown", map[string]any{"site_id": testSiteA, "period": "7d", "dimension": "page"}},
		{"get_breakdown", map[string]any{"site_id": testSiteA, "period": "7d", "dimension": "region"}},
		{"get_breakdown", map[string]any{"site_id": testSiteA, "period": "7d", "dimension": "exit_page"}},
		{"get_realtime", map[string]any{"site_id": testSiteA}},
		{"get_install_snippet", map[string]any{"site_id": testSiteA}},
		{"search_docs", map[string]any{"query": "install"}},
	}
	seen := map[string]bool{}
	var statsOut map[string]any
	for _, c := range calls {
		res, out := callTool(t, s, c.tool, c.args)
		if res.IsError {
			t.Fatalf("%s %v: tool error: %s", c.tool, c.args, toolErrorText(res))
		}
		rs := resolved[c.tool]
		if rs == nil {
			t.Fatalf("%s: no frozen schema; a new tool needs none, but these all existed before M4", c.tool)
		}
		if err := rs.Validate(out); err != nil {
			t.Errorf("%s %v: a client holding the pre-M4 tool list rejects this output: %v", c.tool, c.args, err)
		}
		// * The lists whose items carry keys the frozen schema closes: an empty one validates nothing.
		if list, ok := map[string]string{"list_sites": "sites", "get_daily_series": "days", "get_breakdown": "rows", "get_realtime": "top_pages", "search_docs": "results"}[c.tool]; ok {
			if l, _ := out[list].([]any); len(l) == 0 {
				t.Errorf("%s %v: empty %s, so its per-item keys were never checked", c.tool, c.args, list)
			}
		}
		seen[c.tool] = true
		if c.tool == "get_stats" && statsOut == nil {
			statsOut = out
		}
	}
	for name := range frozen {
		if !seen[name] {
			t.Errorf("%s has a frozen schema but no call here: every tool a client can hold must be checked", name)
		}
	}

	// * The control: one added key and the frozen schema must refuse it.
	doctored := map[string]any{}
	for k, v := range statsOut {
		doctored[k] = v
	}
	doctored["imported"] = map[string]any{"included": false}
	if err := resolved["get_stats"].Validate(doctored); err == nil {
		t.Fatal("the frozen get_stats schema accepted an added key: the validator is not strict, so this test proves nothing")
	}
}
