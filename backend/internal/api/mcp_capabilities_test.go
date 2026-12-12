package api

import (
	"encoding/json"
	"io"
	"net/http"
	"testing"
)

// * The server advertises only what it honours (the M4 conformance run,
// * SEP-2575): tools WITHOUT listChanged — a stateless JSON server never
// * sends a list-changed notification — and nothing else, in both protocol
// * eras. The SDK's defaults also claimed logging and answered prompts and
// * resources it never declared.

const mcp2026Meta = `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}`

func mcp2026Headers(method string) map[string]string {
	return map[string]string{"MCP-Protocol-Version": "2026-07-28", "Mcp-Method": method}
}

func decodeRPC(t *testing.T, resp *http.Response) map[string]any {
	t.Helper()
	b, _ := io.ReadAll(resp.Body)
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("not JSON-RPC (%d): %s", resp.StatusCode, b)
	}
	return m
}

func capsJSON(t *testing.T, m map[string]any) string {
	t.Helper()
	res, _ := m["result"].(map[string]any)
	b, _ := json.Marshal(res["capabilities"])
	return string(b)
}

func TestMCPAdvertisesOnlyWhatItHonours(t *testing.T) {
	env := newMCPEnv(t)
	legacy := decodeRPC(t, rawMCP(t, env.srv.URL+"/mcp", "Bearer "+env.token,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"x","version":"0"}}}`, nil))
	if got := capsJSON(t, legacy); got != `{"tools":{}}` {
		t.Errorf("initialize capabilities = %s, want {\"tools\":{}}", got)
	}
	discover := decodeRPC(t, rawMCP(t, env.srv.URL+"/mcp", "Bearer "+env.token,
		`{"jsonrpc":"2.0","id":2,"method":"server/discover","params":{`+mcp2026Meta+`}}`, mcp2026Headers("server/discover")))
	if got := capsJSON(t, discover); got != `{"tools":{}}` {
		t.Errorf("server/discover capabilities = %s, want {\"tools\":{}}", got)
	}
}

// * Refused in both eras, and every refusal logged exactly once per request.
// * The three methods 2026-07-28 REMOVED (logging/setLevel,
// * resources/(un)subscribe) are refused by the SDK itself before any receiving
// * middleware runs — the M4 review found them refused unlogged — so the line
// * is written by mcpNoteUndeclared, ahead of the SDK, for both eras.
func TestMCPRefusesMethodsOfUndeclaredCapabilities(t *testing.T) {
	logs := captureLogs(t)
	env := newMCPEnv(t)
	params := map[string]string{
		"prompts/list": "", "resources/list": "", "resources/templates/list": "",
		"logging/setLevel":      `"level":"info"`,
		"resources/subscribe":   `"uri":"https://x.test/r"`,
		"resources/unsubscribe": `"uri":"https://x.test/r"`,
	}
	join := func(a, b string) string {
		if a == "" {
			return b
		}
		return a + "," + b
	}
	for method, p := range params {
		legacy := rawMCP(t, env.srv.URL+"/mcp", "Bearer "+env.token,
			`{"jsonrpc":"2.0","id":1,"method":"`+method+`","params":{`+p+`}}`, map[string]string{"MCP-Protocol-Version": "2025-11-25"})
		m := decodeRPC(t, legacy)
		if e, _ := m["error"].(map[string]any); e == nil || e["code"] != float64(-32601) {
			t.Errorf("%s (2025-11-25): %d %v, want error -32601", method, legacy.StatusCode, m)
		}
		cur := rawMCP(t, env.srv.URL+"/mcp", "Bearer "+env.token,
			`{"jsonrpc":"2.0","id":2,"method":"`+method+`","params":{`+join(p, mcp2026Meta)+`}}`, mcp2026Headers(method))
		m = decodeRPC(t, cur)
		if e, _ := m["error"].(map[string]any); cur.StatusCode != http.StatusNotFound || e == nil || e["code"] != float64(-32601) {
			t.Errorf("%s (2026-07-28): %d %v, want 404 + -32601", method, cur.StatusCode, m)
		}
	}
	refusals := logs("mcp method for an undeclared capability refused")
	for method := range params {
		eras := map[any]int{}
		for _, l := range refusals {
			if l["method"] == method {
				eras[l["protocol_version_header"]]++
				if l["principal"] != PrincipalAPIKey {
					t.Errorf("%s: the refusal does not name its principal: %v", method, l)
				}
			}
		}
		if eras["2025-11-25"] != 1 || eras["2026-07-28"] != 1 {
			t.Errorf("%s: refusals logged per era = %v, want exactly one in each", method, eras)
		}
	}

	// * a legacy batch (served as 2025-03-26 without the header, as VS Code
	// * sends): each undeclared method in it is refused and logged
	before := len(refusals)
	resp := rawMCP(t, env.srv.URL+"/mcp", "Bearer "+env.token,
		`[{"jsonrpc":"2.0","id":7,"method":"prompts/list","params":{}},{"jsonrpc":"2.0","id":8,"method":"resources/list","params":{}}]`, nil)
	body, _ := io.ReadAll(resp.Body)
	var batch []map[string]any
	if err := json.Unmarshal(body, &batch); err != nil || len(batch) != 2 {
		t.Fatalf("batch: %d %s", resp.StatusCode, body)
	}
	for _, r := range batch {
		if e, _ := r["error"].(map[string]any); e == nil || e["code"] != float64(-32601) {
			t.Errorf("batch member not refused: %v", r)
		}
	}
	refusals = logs("mcp method for an undeclared capability refused")
	if len(refusals)-before != 2 {
		t.Errorf("a batch of two undeclared methods logged %d refusals, want 2", len(refusals)-before)
	}

	// * nothing is logged for an unauthenticated request (it never reaches the
	// * note), nor for a declared method
	before = len(refusals)
	if r := rawMCP(t, env.srv.URL+"/mcp", "", `{"jsonrpc":"2.0","id":3,"method":"logging/setLevel","params":{"level":"info",`+mcp2026Meta+`}}`,
		mcp2026Headers("logging/setLevel")); r.StatusCode != http.StatusUnauthorized {
		t.Errorf("unauthenticated: %d, want 401", r.StatusCode)
	}
	// * the declared capability still works in both eras
	callTool(t, env.session(t), "list_sites", map[string]any{})
	if after := logs("mcp method for an undeclared capability refused"); len(after) != before {
		t.Errorf("a refusal was logged for an unauthenticated request or a declared method: %v", after[before:])
	}
}
