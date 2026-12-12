package features

// CommunityReleased is the betas the Community Edition has on: the ones Cloud had released to everyone when the
// release was cut. The release export writes this list from Unleash's production state (Community Edition plan,
// Phase 6); between releases it stays as the last release left it. Empty means every beta is off.
var CommunityReleased = []string{"banner-install-check", "barry-watchers", "bots-widget", "daily-summary", "monitoring-on-by-default", "new-funnels", "new-search", "send-to-developer", "site-moments", "summary-lines"}
