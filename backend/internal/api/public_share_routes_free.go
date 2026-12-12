//go:build community && !paid

package api

import (
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
)

// paidShareRoutes: the free Community Edition has no Search Console, Bing, uptime, CDN or page speed pages (Community
// Edition plan, D12 and the pre-launch batch of 10-12-2026).
func paidShareRoutes(*database.Client, *config.Config) []PublicShareRoute { return nil }
