//go:build community

package api

import "strings"

// mcpTagHosts: a Community Edition server serves the script itself and takes its events itself, both at its one
// public origin (base, MCP_PUBLIC_BASE_URL), so the tag names it twice, as the dashboard's tag does. Cloud's is in
// mcp_tag_cloud.go.
func mcpTagHosts(base string) (scriptURL, apiAttr string) {
	origin := strings.TrimRight(strings.ReplaceAll(base, `"`, ""), "/")
	return origin + "/script.js", ` data-api="` + origin + `"`
}
