package api

import (
	"context"
	"strings"

	"github.com/ciphera/pulse-backend/internal/database"
)

// The Uptime module's public reads as the shared code knows them: the maintenance notice's (uptime_notice.go) and the
// status page's (uptime_status_page.go), both paid features. Their paths are here because the CORS middleware answers
// them "*" and the request logger redacts the notice's domain in every edition; the notice's store interfaces because
// the free edition's stub names them.
const (
	PathUptimeNotice       = "/api/v1/uptime-notice/:domain"
	PathUptimeNoticePrefix = "/api/v1/uptime-notice/"
	// PathPublicStatusPagePrefix is a published status page's public read (uptime_status_page.go, a paid feature), which
	// the page asks from pulse.ciphera.net and, once a site connects its own domain, from that domain: the CORS
	// middleware answers it "*" without credentials.
	PathPublicStatusPagePrefix = "/api/v1/status-pages/"
)

// UptimeNoticeSites resolves the site a page's domain names, as ingest does (the cached store the tracker's routes share).
type UptimeNoticeSites interface {
	GetSiteForIngestDomain(ctx context.Context, domain string) (*database.Site, error)
}

// UptimeNoticeWindows lists a site's planned work (database.Client.ListUptimeMaintenance).
type UptimeNoticeWindows interface {
	ListUptimeMaintenance(ctx context.Context, siteID string) ([]*database.UptimeMaintenanceWindow, error)
}

// redactUptimeNoticePath keeps the domain out of the request log line for PathUptimeNotice: every visitor of a site
// with the notice's tag asks it, so a line naming the site and the minute would be a record of a visit.
func redactUptimeNoticePath(path string) string {
	if strings.HasPrefix(path, PathUptimeNoticePrefix) {
		return PathUptimeNoticePrefix + "[REDACTED]"
	}
	return path
}
