package api

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// The two older free tools, get_install_snippet and search_docs, are off the meter with a limit of their own, as
// get_install_status is (mcpFreeToolLimit; the connector's design, section 8, F1 and F4): a team whose month is used
// up still gets them, nothing is charged, the 61st call of a minute is refused with the seconds to wait and words that
// name the tool, each tool counts apart, and when the count cannot be kept the call is served.
//
// MUTATION CHECK: register either tool with addMCPTool again and the call over the team's budget is refused; give it
// no limit of its own (own nil) and nothing is counted under the tool's key; raise the limit and the 61st call is
// served.
func TestMCPFreeToolsAreOffTheMeterWithALimitOfTheirOwn(t *testing.T) {
	for _, tc := range []struct {
		tool   string
		args   map[string]any
		outKey string
		other  string
	}{
		{"get_install_snippet", map[string]any{"site_id": testSiteA}, "snippet", "search_docs"},
		{"search_docs", map[string]any{"query": "install"}, "results", "get_install_snippet"},
	} {
		env := newMCPEnv(t)
		s := env.session(t)
		month := time.Now().UTC().Format("2006-01")
		orgMeter, keyMeter := "pulse:apiquota:org:"+testOrgA+":"+month, "pulse:apiquota:key:"+liveKey().ID+":"+month
		otherArgs := map[string]any{"site_id": testSiteA}
		if tc.other == "search_docs" {
			otherArgs = map[string]any{"query": "install"}
		}

		// The team's month is used up: a paid tool is refused, this one is answered.
		env.redis.Set(orgMeter, "10001")
		if res, _ := callTool(t, s, "get_stats", map[string]any{"site_id": testSiteA}); !res.IsError {
			t.Fatalf("%s: the control failed: a paid tool was served over the budget, so the next line proves nothing", tc.tool)
		}
		if res, out := callTool(t, s, tc.tool, tc.args); res.IsError || out[tc.outKey] == nil {
			t.Fatalf("%s: with the team's month used up: %s; want it served", tc.tool, toolErrorText(res))
		}
		env.redis.Del(orgMeter)
		env.redis.Del(keyMeter)

		for i := 2; i <= 60; i++ {
			if res, _ := callTool(t, s, tc.tool, tc.args); res.IsError {
				t.Fatalf("%s: call %d of the minute: %s; want it served", tc.tool, i, toolErrorText(res))
			}
		}
		for _, k := range []string{orgMeter, keyMeter} {
			if env.redis.Exists(k) {
				got, _ := env.redis.Get(k)
				t.Errorf("%s: the meter %s = %s after sixty calls; want nothing charged", tc.tool, k, got)
			}
		}
		limitKey := mcpToolLimitPrefix + tc.tool + ":" + PrincipalAPIKey + ":" + liveKey().ID
		if got, _ := env.redis.Get(limitKey); got != "60" {
			t.Errorf("%s: the tool's own count = %q under %s; want 60 (keys: %v)", tc.tool, got, limitKey, env.redis.Keys())
		}
		if ttl := env.redis.TTL(limitKey); ttl <= 0 || ttl > time.Minute {
			t.Errorf("%s: the count's time to live = %s; want within a minute", tc.tool, ttl)
		}

		res, _ := callTool(t, s, tc.tool, tc.args)
		text := toolErrorText(res)
		if !res.IsError || !strings.Contains(text, `"type":"rate_limited"`) {
			t.Fatalf("%s: the 61st call of a minute: %s; want a rate_limited tool error", tc.tool, text)
		}
		var refusal struct {
			Error struct {
				Message    string `json:"message"`
				RetryAfter int64  `json:"retry_after_seconds"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(text), &refusal); err != nil || refusal.Error.RetryAfter < 1 || refusal.Error.RetryAfter > 60 {
			t.Errorf("%s: the refusal %s: want the seconds to wait, 1 to 60 (%v)", tc.tool, text, err)
		}
		if want := "Too many requests. This key can call " + tc.tool + " 60 times a minute."; refusal.Error.Message != want {
			t.Errorf("%s: the refusal's words = %q; want %q", tc.tool, refusal.Error.Message, want)
		}
		// The other free tool counts apart, and the limit is over when its minute is.
		if res, _ := callTool(t, s, tc.other, otherArgs); res.IsError {
			t.Errorf("%s: %s after this tool's limit: %s; want it served", tc.tool, tc.other, toolErrorText(res))
		}
		env.redis.FastForward(61 * time.Second)
		if res, _ := callTool(t, s, tc.tool, tc.args); res.IsError {
			t.Errorf("%s: a minute later: %s; want it served again", tc.tool, toolErrorText(res))
		}

		// A usage row for every call, none with a cost.
		for _, r := range env.usage.wait(t, 64) {
			if r.Tool != nil && *r.Tool == tc.tool && r.CostUnits != nil {
				t.Errorf("%s: a usage row carries a cost: %+v", tc.tool, r)
			}
		}

		// The count cannot be kept: the call is served (it answered "unavailable" while on the meter).
		down := newMCPEnv(t)
		ds := down.session(t)
		down.redis.Close()
		if res, _ := callTool(t, ds, tc.tool, tc.args); res.IsError {
			t.Errorf("%s: with Redis away: %s; want the call served", tc.tool, toolErrorText(res))
		}
	}
}
