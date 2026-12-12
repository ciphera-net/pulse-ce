package features

import "sort"

// CommunityOn is the betas the Community Edition turns on by its own ruling, whatever Cloud has released. The
// release export rewrites CommunityReleased from Cloud's state and leaves this list as it is.
//   - SetupFlow: the new setup screens are the Community Edition's onboarding (Community Edition plan, Log
//     08-12-2026), so its server asks for a site's picture as soon as the site is added, as those screens expect.
var CommunityOn = []string{SetupFlow}

// CommunityBetas is every beta the Community Edition has on: CommunityReleased and CommunityOn, once each, sorted.
func CommunityBetas() []string {
	seen := map[string]bool{}
	out := []string{}
	for _, list := range [][]string{CommunityReleased, CommunityOn} {
		for _, flag := range list {
			if !seen[flag] {
				seen[flag] = true
				out = append(out, flag)
			}
		}
	}
	sort.Strings(out)
	return out
}
