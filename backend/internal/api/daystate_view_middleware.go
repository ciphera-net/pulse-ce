package api

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/ciphera/pulse-backend/internal/database"
)

// DaystateViewMiddleware records, after a successful read, that the route's site was viewed: the
// signal the day-state builder (cmd/pulse-daystate) uses to keep that site's open day (today)
// rebuilt every ~30 s (daystate_site_views, DAYSTATE_OPEN_DAY_WINDOW). Every dashboard read of a
// site counts — any range, Today alone, live polls, every card endpoint, a share link — and it runs
// AFTER the handler, so a response served from any cache still counts. A 4xx does not (401, 403,
// 404, a 429 from the rate limiter that aborts before the handler): nobody was shown the site. A
// 5xx DOES: somebody is trying to view the site, and a read that failed because the open day's
// state was cold is exactly the one that needs the builder to warm it — counting only successes
// would leave a site whose only requests fail out of the window for good.
//
// PULSE-350 (pulse-backend#1086): the view used to be recorded only inside the dashboard route's
// day-state branch, i.e. only for an uncached, day-state-SHAPED dashboard range — never Today alone,
// live, or a card. A site viewed continuously on Today and live therefore dropped out of the
// builder's window 30 minutes after its last multi-day dashboard load, its open day stopped being
// rebuilt (measured on the largest site 07-10-2026: rebuilt every ~36 s until 14:29:43, then not for
// 189 s while the dashboard was in use), and its next range including today found the open day
// stale: the raw build was refused for size and the read fell back to the Postgres dashboard build,
// 49.7 s. Card reads of Today depend on the open day too since PULSE-349.
//
// recordDaystateViewed bounds the Postgres write to once per site per minute per pod and runs it
// off the request path, so this costs a map lookup per request.
//
// A handler PANIC counts too: gin.Recovery (registered globally, outside this middleware) turns it
// into a 500, but it unwinds through here before any status is written, so the deferred recover
// records the view as the failed read it is and re-panics for Recovery to answer.
func DaystateViewMiddleware(db *database.Client) gin.HandlerFunc {
	return func(c *gin.Context) {
		defer func() {
			if r := recover(); r != nil {
				recordDaystateViewForStatus(c, db, http.StatusInternalServerError)
				panic(r)
			}
		}()
		c.Next()
		recordDaystateViewForStatus(c, db, c.Writer.Status())
	}
}

func recordDaystateViewForStatus(c *gin.Context, db *database.Client, status int) {
	if status < 200 || (status >= 300 && status < 500) {
		return
	}
	id, err := uuid.Parse(c.Param("id"))
	if err != nil {
		return
	}
	recordDaystateViewed(db, id.String())
}
