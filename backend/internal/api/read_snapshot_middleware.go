package api

import (
	"time"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/database"
)

// ReadSnapshotMiddleware stamps the request's ClickHouse read snapshot when it arrives (PULSE-308):
// one instant, shared by every ClickHouse arm the request runs, so the CDC watermark wait is paid
// once per request instead of once per arm (database/read_snapshot.go has the measurement and the
// reasoning).
//
// The snapshot is written to BOTH places a handler's context can come from: the request context
// (c.Request.Context(), and anything derived from it), and the gin context's Keys under
// database.ReadSnapshotGinKey, for handlers that pass the *gin.Context itself as their context —
// the engine does not enable ContextWithFallback, so gin never forwards a typed key to the
// request context.
func ReadSnapshotMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		now := time.Now()
		c.Request = c.Request.WithContext(database.WithReadSnapshot(c.Request.Context(), now))
		c.Set(database.ReadSnapshotGinKey, now)
		c.Next()
	}
}
