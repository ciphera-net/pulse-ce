//go:build community && !paid

package main

import (
	"context"

	"github.com/ciphera/pulse-backend/internal/alerts"
	"github.com/ciphera/pulse-backend/internal/analytics/chdash"
	"github.com/ciphera/pulse-backend/internal/api"
	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/dataimport"
	"github.com/ciphera/pulse-backend/internal/distributed"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/jobs"
	"github.com/ciphera/pulse-backend/internal/performance"
	"github.com/ciphera/pulse-backend/internal/permissions"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

// The free Community Edition has none of the paid features (Community Edition plan, D12 and §15): the AI analyst;
// uptime, page speed and CDN monitoring; growth and scheduled reports; the team's audit log; and since the pre-launch
// batch of 10-12-2026, email (the free edition sends none) and Search Console and Bing. Each call below starts
// nothing and mounts nothing, so their routes answer the router's 404 and their jobs never run; paid.go holds what
// Cloud and the paid edition wire at the same places. Their code is not in this build and leaves the release export
// with it.
type paidFeatures struct{}

func (*paidFeatures) startUptimeChecker(context.Context, *database.Client, *distributed.Lock) {}

func (*paidFeatures) startIncidentPictures(context.Context, *database.Client, *performance.Runner) {}

func (*paidFeatures) startUptimeAlerts(context.Context, *database.Client, *config.Config, features.Flags) {
}

func (*paidFeatures) mountHeartbeat(*gin.Engine, *database.Client, *redis.Client, *config.Config) {}

func (*paidFeatures) mountUptimeWorkers(context.Context, *gin.Engine, *database.Client, *config.Config) {
}

func (*paidFeatures) mountUptimeNotice(*gin.RouterGroup, api.UptimeNoticeSites, *database.Client, features.Flags, *config.Config) {
}

func (*paidFeatures) mountPublicStatusPages(*gin.Engine, *database.Client, *redis.Client, *config.Config, features.Flags) {
}

func (*paidFeatures) startPerformanceChecker(context.Context, *database.Client, *performance.Runner, *alerts.Alerter,
	*distributed.Lock) {
}

func (*paidFeatures) startMonitoringDefault(context.Context, *database.Client, *distributed.Lock, *config.Config,
	features.Flags) {
}

func (*paidFeatures) startAnalystWatch(context.Context, *database.Client, *config.Config, features.Flags,
	api.BotFilterSummaryHolds, *distributed.Lock) {
}

func (*paidFeatures) attachAnalyst(*jobs.WeeklySummaryJob) {}

func (*paidFeatures) startCDNSync(context.Context, *database.Client, *config.Config, *distributed.Lock, *alerts.Alerter) {
}

func (*paidFeatures) startReports(context.Context, *database.Client, *config.Config, *performance.Runner,
	*cloudServices, *redis.Client, *distributed.Lock, features.Flags) {
}

func (*paidFeatures) startPerformanceReports(context.Context, *database.Client, *distributed.Lock, *config.Config,
	features.Flags) {
}

func (*paidFeatures) startPurgers(context.Context, *database.Client, *distributed.Lock, *config.Config, *alerts.Alerter) {
}

func (*paidFeatures) registerPublicReports(*gin.RouterGroup) {}

func (*paidFeatures) mountAnalyst(*gin.RouterGroup, *config.Config, features.Flags, *database.Client, *redis.Client,
	*permissions.Resolver, api.RealtimeReader, api.BotFilterSummaryHolds) {
}

func (*paidFeatures) mountCDN(*gin.RouterGroup, *database.Client, *config.Config, func(permissions.Permission) gin.HandlerFunc) {
}

func (*paidFeatures) mountUptime(*gin.RouterGroup, *database.Client, *config.Config, features.Flags,
	func(permissions.Permission) gin.HandlerFunc) {
}

func (*paidFeatures) mountPerformance(*gin.RouterGroup, *database.Client, features.Flags, *performance.Runner,
	*distributed.Lock, func(permissions.Permission) gin.HandlerFunc) {
}

func (*paidFeatures) mountReports(*gin.RouterGroup, *redis.Client, *config.Config, func(permissions.Permission) gin.HandlerFunc) {
}

func (*paidFeatures) mountAudit(*gin.Engine, *database.Client, *config.Config, redis.Cmdable, *redis.Client,
	func(permissions.Permission) gin.HandlerFunc) {
}

// * Email: the jobs that send, the import's notices and the setup link by email. The notification chokepoint drops
// * whatever the shared code still produces (internal/database, produceToIris).

func (*paidFeatures) startInstallSilent(context.Context, *database.Client, *distributed.Lock, *config.Config,
	features.Flags, *chdash.Client) {
}

func (*paidFeatures) startPageDecayWatch(context.Context, *database.Client, *distributed.Lock, *config.Config,
	features.Flags) {
}

func (*paidFeatures) startRejectedEvents(context.Context, *database.Client, *distributed.Lock, *config.Config,
	features.Flags) {
}

func (*paidFeatures) startRetentionNotice(context.Context, *database.Client, *distributed.Lock, features.Flags) {
}

// importNotifier: none, so the import's worker and the erasure handler send nothing (a nil notifier is a no-op).
func (*paidFeatures) importNotifier(*database.Client, features.Flags, *config.Config) *dataimport.Notifier {
	return nil
}

// startSummaries: no summaries, and no jobs for Cloud's views (the Community Edition has none of them).
func (*paidFeatures) startSummaries(context.Context, *database.Client, *config.Config, *api.SummaryReader,
	api.BotFilterSummaryHolds, *distributed.Lock, features.Flags) (*jobs.WeeklySummaryJob, *jobs.MonthlySummaryJob,
	*jobs.YearlySummaryJob) {
	return nil, nil, nil
}

func (*paidFeatures) startSiteMoments(context.Context, *database.Client, *config.Config, *distributed.Lock,
	features.Flags) {
}

func (*paidFeatures) mountSetupLinkEmail(*gin.RouterGroup, *database.Client, *redis.Client, *config.Config,
	func(permissions.Permission) gin.HandlerFunc) {
}

// * Search Console and Bing.

func (*paidFeatures) startGSCSync(context.Context, *database.Client, *config.Config, *distributed.Lock, *alerts.Alerter) {
}

// gscTriggerSync: no Search Console to sync. Only Cloud's billing asks for it, which this edition does not have.
func (*paidFeatures) gscTriggerSync() func(string) { return func(string) {} }

func (*paidFeatures) startBingSync(context.Context, *database.Client, *config.Config, *distributed.Lock, *alerts.Alerter) {
}

func (*paidFeatures) mountSearch(*gin.RouterGroup, *database.Client, *config.Config, features.Flags,
	func(permissions.Permission) gin.HandlerFunc) {
}

func (*paidFeatures) mountSearchCallback(*gin.RouterGroup, *database.Client, *config.Config) {}
