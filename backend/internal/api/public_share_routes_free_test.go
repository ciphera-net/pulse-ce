//go:build community && !paid

package api

import (
	"strings"
	"testing"
)

// TestCommunityFreeShareSurfaceHasNoSearchPage: the free Community Edition's public share surface serves no Search
// Console or Bing read (the pre-launch batch of 10-12-2026: paid features of the self-hosted editions, as the CDN is),
// read from the real list the server registers (PublicShareRouteList).
//
// MUTATION CHECK: move a Search route back into PublicShareRouteList's own list and it fails.
func TestCommunityFreeShareSurfaceHasNoSearchPage(t *testing.T) {
	list := productionShareList(t)
	if len(list) < 20 {
		t.Fatalf("the share list has %d routes: the read is broken", len(list))
	}
	for _, r := range list {
		if r.Page == SharePageSearch || strings.Contains(r.Path, "/gsc") || strings.Contains(r.Path, "/bing") {
			t.Errorf("the free edition's share surface serves %s (page %q)", r.Path, r.Page)
		}
	}
}
