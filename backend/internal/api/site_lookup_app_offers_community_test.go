//go:build community

package api

// slaOffers: the Community Edition has no billing, so slaTeamBook holds no offers (site_lookup_app_offers_test.go).
type slaOffers = map[string]struct{}
