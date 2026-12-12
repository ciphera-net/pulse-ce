//go:build !community

package api

// mcpTagHosts: Cloud's tag loads the script from its CDN and leaves the API out, since the script sends to Cloud's API
// by default. The Community Edition's is in mcp_tag_community.go.
func mcpTagHosts(string) (scriptURL, apiAttr string) {
	return "https://js.ciphera.net/script.js", ""
}
