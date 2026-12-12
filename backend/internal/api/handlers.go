package api

import (
	"context"
	"net/http"
	"time"

	"github.com/ciphera/pulse-backend/internal/cache"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/realtime"
	"github.com/gin-gonic/gin"
)

// * HealthCheckHandler provides basic health status for load balancers
// * Returns 200 OK if the service is running (quick check)
// Version is set at build time or read from the VERSION file at startup.
var Version = "dev"

func HealthCheckHandler(c *gin.Context) {
	c.JSON(http.StatusOK, gin.H{
		"status":  "healthy",
		"service": "pulse-backend",
		"version": Version,
	})
}

// * ReadyCheckHandler provides detailed readiness checks for orchestrators
// * Checks database, cache, and realtime tracker connectivity before returning ready
// * Returns 503 if any critical dependency is unavailable
func ReadyCheckHandler(db *database.Client, dashboardCache *cache.DashboardCache, realtimeTracker *realtime.Tracker) gin.HandlerFunc {
	return func(c *gin.Context) {
		ctx, cancel := context.WithTimeout(c.Request.Context(), 3*time.Second)
		defer cancel()

		services := make(map[string]string)
		httpStatus := http.StatusOK
		ready := true

		// * Check database connectivity
		if err := db.HealthCheck(ctx); err != nil {
			services["database"] = "disconnected"
			httpStatus = http.StatusServiceUnavailable
			ready = false
		} else {
			services["database"] = "connected"
		}

		// * Check Redis/cache connectivity (optional but recommended)
		if dashboardCache != nil {
			if err := dashboardCache.HealthCheck(ctx); err != nil {
				services["cache"] = "disconnected"
				httpStatus = http.StatusServiceUnavailable
				ready = false
			} else {
				services["cache"] = "connected"
			}
		} else {
			services["cache"] = "not_configured"
		}

		// * Check realtime tracker connectivity (optional but recommended)
		if realtimeTracker != nil {
			if err := realtimeTracker.HealthCheck(ctx); err != nil {
				services["realtime"] = "disconnected"
				httpStatus = http.StatusServiceUnavailable
				ready = false
			} else {
				services["realtime"] = "connected"
			}
		} else {
			services["realtime"] = "not_configured"
		}

		// * Get connection pool statistics for monitoring
		poolStats := db.GetPoolStats()
		poolHealthy := db.IsPoolHealthy()
		if !poolHealthy {
			httpStatus = http.StatusServiceUnavailable
			ready = false
		}

		c.JSON(httpStatus, gin.H{
			"ready":        ready,
			"service":      "pulse-backend",
			"services":     services,
			"pool_stats":   poolStats,
			"pool_healthy": poolHealthy,
		})
	}
}
