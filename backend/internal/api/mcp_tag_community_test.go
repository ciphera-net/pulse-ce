//go:build community

package api

import "testing"

// The tag a connected assistant is given names the server itself, for the script and for the events: Cloud's hosts
// would send a self-hosted site's visits to Cloud.
func TestCommunityMCPInstallTagNamesTheServer(t *testing.T) {
	got := mcpInstallTag("example.com", "0123456789abcdef", "https://analytics.example.org/")
	want := `<script defer data-domain="example.com" data-site-key="0123456789abcdef" data-api="https://analytics.example.org" src="https://analytics.example.org/script.js"></script>`
	if got != want {
		t.Fatalf("tag =\n%s\nwant\n%s", got, want)
	}
	if got := mcpInstallTag("example.com", "", "https://a.example.org"); got != `<script defer data-domain="example.com" data-api="https://a.example.org" src="https://a.example.org/script.js"></script>` {
		t.Fatalf("a site without a key: %s", got)
	}
}
