//go:build community

package api

import (
	"time"

	"github.com/gin-gonic/gin"
)

// The edge spool (spool_replay.go) is Cloud's: a standby script at the CDN keeps events while the origin is down and
// replays them once it is back. The Community Edition has none, so no request is a replay, and these give every
// request the answers Cloud gives a live one.

func isReplay(*gin.Context) bool { return false }

func eventTime(_ *gin.Context, now time.Time) time.Time { return now }

func identityAddress(c *gin.Context, _ string) string { return getClientIP(c) }
