package api

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/features"
	"github.com/ciphera/pulse-backend/internal/metrics"
	"github.com/ciphera/pulse-backend/internal/sitescan"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

// * Changing a site's address until its first visit (03-12-2026;
// * an internal note). Ruling R10: free to change while the site has
// * no data, locked once visits are counted.
// *
// * Two routes on the site: POST /api/v1/sites/:id/address/lookup says what a change to a typed address would do and
// * changes nothing; PUT /api/v1/sites/:id/address makes it. ONE function gives the verdict for both
// * (siteAddressVerdict), so the look can never promise what the change then refuses for another reason.
// *
// * 🔴 Why the lock: a visitor's and a visit's hash are salted with the site's registered address, so a change after
// * the first visit would split every visitor in two. There is no way around it here: no switch, no admin route.
// *
// * 🔴 The typed address is never logged on either route. The audit row in the team's own log carries both
// * addresses: that is the record the team keeps of its own change.

const (
	// siteAddressChangesPerDay bounds how often one site's address may be changed in a day (a UTC day): an address
	// is not something to flip, and every change clears what was read at the old one. It counts changes that were
	// MADE: a request that is refused, or fails, gives its place back (siteAddressGiveBack).
	siteAddressChangesPerDay int64 = 10
	siteAddressLimitPrefix         = "pulse:site-address:day:"
	// siteAddressCountTimeout is the time one step on the day's count is given (taking a place, giving one back).
	// The count runs whether or not the client is still there, so it needs an end of its own.
	//
	// 🔴 It is not a hard end. The shared Redis client does not put a context's deadline on a command that is
	// already on the wire (go-redis's ContextTimeoutEnabled is off for this client, as for all its callers): the
	// context is looked at while waiting for a connection and before another try, and a command that Redis does not
	// answer ends at the client's own read timeout, three seconds. So a step ends after about three seconds at the
	// latest, and what this time does is keep it from being tried again (a second try of the count could count
	// the request twice).
	siteAddressCountTimeout = 2 * time.Second
)

// siteAddressAfterTimeout is the time EACH of the two steps after a change that was made is given, each by itself:
// the audit row, then two keys in Redis. They run whether or not the client is still there, so each needs an end of
// its own, and never a shared one: the second step must not be left with what the first did not use.
//
// What really ends them. The audit row's own statement ends sooner (database.InsertAuditLog, three seconds). The
// Redis delete is not cut at this time (siteAddressCountTimeout says why): this time stops a further try once it
// has passed, so a Redis that does not answer costs two tries of three seconds, about six and a half in all, in
// place of the client's four. A variable only so that a test can make a stalled step short.
var siteAddressAfterTimeout = 5 * time.Second

// siteAddressGiveBack takes one off a site's count of the day's changes, for a request that counted itself and then
// made no change. Only while the key exists: a count that ran out in between must not come back as a key without
// an end.
var siteAddressGiveBack = redis.NewScript(`
if redis.call("EXISTS", KEYS[1]) == 1 then
	return redis.call("DECR", KEYS[1])
end
return 0
`)

// SiteAddressAnswer is what both routes answer: the look-up with 200 whatever the verdict, the change with 200 for
// "ok" and 409 for every other verdict.
type SiteAddressAnswer struct {
	// Host is the address as Pulse would register it. Absent when Change is "invalid".
	Host string `json:"host,omitempty"`
	// Change: "ok", "same", "invalid", "locked", "attached", "yours", "pending_deletion" or "taken".
	Change string `json:"change"`
	// Attached lists what is connected to the site and was matched to its address, only with Change "attached":
	// "search_console", "bing", "cdn", "import". The person removes those first.
	Attached []string `json:"attached,omitempty"`
	// SiteID names the team's other live site at the address, only with Change "yours" (which a person whose role
	// is limited to some sites gets only for a site granted to that role; any other reads "taken").
	SiteID string `json:"site_id,omitempty"`
	// Look is what Pulse found at the new address, only from the look-up route and only with Change "ok".
	Look *SiteLookupAppLook `json:"look,omitempty"`
}

// siteAddressRefusal is the change route's 409: the verdict as `code` (and as `error`, a code and never a sentence:
// the words are the screen's), with the verdict's own fields beside it.
type siteAddressRefusal struct {
	Error string `json:"error"`
	Code  string `json:"code"`
	SiteAddressAnswer
}

// siteAddressStore is what the two routes read and write: the database in production.
type siteAddressStore interface {
	SiteAccessStore
	roleSiteReader
	SiteAddressHolder(ctx context.Context, host, orgID, exceptSiteID string) (database.AddressHolder, string, error)
	SiteHasCountedVisits(ctx context.Context, siteID string) (bool, error)
	SiteAddressAttachments(ctx context.Context, siteID string) ([]string, error)
	// ChangeSiteAddress makes the change, or does not: from is the address it replaced, read under its own lock.
	ChangeSiteAddress(ctx context.Context, siteID, host string) (from string, changed bool, err error)
	InsertAuditLog(ctx context.Context, orgID string, actorID *string, actorEmail *string, action, resourceType string, payload interface{}) error
}

// siteAddressRequest is the body of both routes.
type siteAddressRequest struct {
	Site string `json:"site"`
}

// siteAddressVerdict says what changing site's address to typed would do, and changes nothing. When several reasons
// hold, the first of this order answers: invalid, same, locked, attached, yours, pending_deletion, taken, ok.
//
// It reads the database only: no outside call, so the change itself never depends on one.
func siteAddressVerdict(c *gin.Context, store siteAddressStore, site *database.Site, orgID, typed string) (SiteAddressAnswer, error) {
	ctx := c.Request.Context()
	host, err := sitescan.SiteHost(typed)
	if err != nil {
		return SiteAddressAnswer{Change: "invalid"}, nil
	}
	answer := SiteAddressAnswer{Host: host}
	if host == site.Domain {
		answer.Change = "same"
		return answer, nil
	}
	// * The demo is never changed (its own fence refuses the request before this; the statement refuses it again).
	if site.FirstEventAt != nil || site.IsDemo {
		answer.Change = "locked"
		return answer, nil
	}
	// * The lock's second witness, for a visit the row does not show. Ingest stamps a site's first visit before it
	// * accepts the event (database.Client.StampFirstVisitAt), so a visit accepted under that rule is on the row
	// * read above. A visit accepted under the rule before it (the event buffer stamped a site only after its
	// * flush, and a stamp that failed was not tried again until the site's next event) can be missing there; the
	// * count of accepted events is kept by its own flusher, which sends a failed flush again until it is stored
	// * (database.SiteHasCountedVisits).
	counted, err := store.SiteHasCountedVisits(ctx, site.ID)
	if err != nil {
		return SiteAddressAnswer{}, err
	}
	if counted {
		answer.Change = "locked"
		return answer, nil
	}
	attached, err := store.SiteAddressAttachments(ctx, site.ID)
	if err != nil {
		return SiteAddressAnswer{}, err
	}
	if len(attached) > 0 {
		answer.Change, answer.Attached = "attached", attached
		return answer, nil
	}
	// * Who holds the new address, this site itself left out: a site registered as www.example.com may become
	// * example.com, which its own row would otherwise hold as the twin.
	holder, holderID, err := store.SiteAddressHolder(ctx, host, orgID, site.ID)
	if err != nil {
		return SiteAddressAnswer{}, err
	}
	switch holder {
	case database.AddressYours:
		// * As the app's look-up: a role limited to some sites learns of the team's other site only when that
		// * site is granted to it (site_lookup_app.go, the security review's F1).
		sees, err := callerSeesSite(c, store, holderID)
		if err != nil {
			return SiteAddressAnswer{}, err
		}
		if sees {
			answer.Change, answer.SiteID = "yours", holderID
		} else {
			answer.Change = "taken"
		}
	case database.AddressPendingYours:
		answer.Change = "pending_deletion"
	case database.AddressTaken:
		answer.Change = "taken"
	default:
		answer.Change = "ok"
	}
	return answer, nil
}

// siteForAddressChange loads the site of the request for the caller's team, or answers and returns nil: a site of
// another team is 403 (verifySiteOwnership), and one that waits to be deleted is no site to change (404).
func siteForAddressChange(c *gin.Context, store siteAddressStore) (*database.Site, string) {
	siteID, ok := RequireUUIDParam(c, "id")
	if !ok {
		return nil, ""
	}
	site := verifySiteOwnership(c, store, siteID)
	if site == nil {
		return nil, ""
	}
	if site.DeletedAt != nil {
		c.JSON(http.StatusNotFound, gin.H{"error": "Site not found"})
		return nil, ""
	}
	return site, *site.OrganizationID
}

// readSiteAddressRequest reads the body both routes take, or answers 400 and returns false.
func readSiteAddressRequest(c *gin.Context) (string, bool) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, siteLookupMaxBody)
	var req siteAddressRequest
	if err := c.ShouldBindJSON(&req); err != nil || req.Site == "" || len(req.Site) > sitescan.MaxInputLength {
		BadRequest(c, "Invalid request body")
		return "", false
	}
	return req.Site, true
}

// SiteAddressLookupHandler is POST /api/v1/sites/:id/address/lookup: what changing this site's address to a typed
// one would do, and, when it would be made, what Pulse found there. It changes nothing. A nil looker, Redis or
// flags leaves the verdict working and answers every look as unchecked.
func SiteAddressLookupHandler(store siteAddressStore, flags features.Flags, rdb *redis.Client, looker SiteLooker, resolver sitescan.Resolver) gin.HandlerFunc {
	if resolver == nil {
		resolver = net.DefaultResolver
	}
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		userID, _ := c.Get("userID")
		userIDStr, _ := userID.(string)
		if userIDStr == "" {
			c.JSON(http.StatusUnauthorized, gin.H{"error": "Authentication required"})
			return
		}
		site, orgID := siteForAddressChange(c, store)
		if site == nil {
			return
		}
		typed, ok := readSiteAddressRequest(c)
		if !ok {
			return
		}
		answer, err := siteAddressVerdict(c, store, site, orgID, typed)
		if err != nil {
			slog.Error("site address look-up: the verdict could not be read", "error", err, "siteID", site.ID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to check domain"})
			return
		}
		// * The look, only for a change that would be made: for every other verdict the screen has to say why it
		// * would not, and an outside call would be spent on nothing.
		if answer.Change == "ok" {
			answer.Look, _ = siteLookForApp(c.Request.Context(), flags, rdb, looker, resolver, userIDStr, answer.Host)
		}
		metrics.SiteAddressTotal.WithLabelValues("lookup", answer.Change).Inc()
		c.JSON(http.StatusOK, answer)
	}
}

// ChangeSiteAddressHandler is PUT /api/v1/sites/:id/address. It makes the change only on the verdict "ok"; any other
// verdict is 409 with the verdict as its code and the same fields, and the site is untouched. It never looks at the
// address: looking is the other route's job, and a change must not depend on an outside call. A change that was
// made asks for the site's picture at its new address (pictures; nil asks for none).
func ChangeSiteAddressHandler(store siteAddressStore, rdb *redis.Client, pictures *SitePictureTrigger) gin.HandlerFunc {
	refuse := func(c *gin.Context, answer SiteAddressAnswer) {
		metrics.SiteAddressTotal.WithLabelValues("change", answer.Change).Inc()
		c.JSON(http.StatusConflict, siteAddressRefusal{Error: answer.Change, Code: answer.Change, SiteAddressAnswer: answer})
	}
	return func(c *gin.Context) {
		c.Header("Cache-Control", "no-store")
		ctx := c.Request.Context()
		site, orgID := siteForAddressChange(c, store)
		if site == nil {
			return
		}
		typed, ok := readSiteAddressRequest(c)
		if !ok {
			return
		}
		answer, err := siteAddressVerdict(c, store, site, orgID, typed)
		if err != nil {
			slog.Error("site address change: the verdict could not be read", "error", err, "siteID", site.ID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to check domain"})
			return
		}
		if answer.Change != "ok" {
			refuse(c, answer)
			return
		}

		// * At most ten changes a day for one site. The count is kept in Redis; without it the change is refused,
		// * because an uncounted change is the wrong failure. The request counts itself BEFORE the change, for that
		// * reason, and gives its place back when no change is made: refused over the limit, refused by the
		// * statement, or failed. Best effort: a place that could not be given back stays taken until the day ends.
		if rdb == nil {
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "busy"})
			return
		}
		// * 🔴 From here on the request no longer depends on its client. Everything was read and judged; a person
		// * who closes the tab right after pressing the button has still asked for the change. On the request's own
		// * context a client that left would cancel a step half way: the count taken and nothing changed, the
		// * statement cut short, or, worst, only what comes after it, an address changed with no record of who
		// * changed it from what. So the count, the change and the two steps after it run on a context the client's
		// * leaving does not end, each with an end of its own (siteAddressCountTimeout, the statement's own
		// * timeout, siteAddressAfterTimeout; the two constants say what really ends a step in Redis).
		done := context.WithoutCancel(ctx)
		limitKey := siteAddressLimitPrefix + time.Now().UTC().Format("2006-01-02") + ":" + site.ID
		countCtx, cancelCount := context.WithTimeout(done, siteAddressCountTimeout)
		changes, err := incrWithin(countCtx, rdb, limitKey, 25*time.Hour)
		cancelCount()
		if err != nil {
			// * Whether Redis counted this request is not known when its answer did not arrive. The place is NOT
			// * given back: one given back that was never taken would hand out an eleventh change. After a fault
			// * of Redis a site can therefore be one change short for that day.
			slog.Error("site address change: the limit store did not answer", "error", err, "siteID", site.ID)
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": "busy"})
			return
		}
		giveBack := func() {
			bctx, cancel := context.WithTimeout(done, siteAddressCountTimeout)
			defer cancel()
			if err := siteAddressGiveBack.Run(bctx, rdb, []string{limitKey}).Err(); err != nil {
				slog.Warn("site address change: a place in the day's count was not given back", "error", err, "siteID", site.ID)
			}
		}
		if changes > siteAddressChangesPerDay {
			giveBack()
			metrics.SiteAddressTotal.WithLabelValues("change", "limited").Inc()
			c.JSON(http.StatusTooManyRequests, gin.H{"error": "limited"})
			return
		}

		// * The change decides, not the verdict above: it locks the site's row and judges every condition again, so
		// * a first visit stamped or a connection written before it took the lock is seen, and the answer is theirs.
		// * No visit that a server of this build accepts slips past it: ingest stamps a site's first visit under
		// * its address before it accepts the event (database.Client.StampFirstVisitAt), in a statement that waits
		// * for this lock or is waited for by it. What it cannot see is named where it is made
		// * (database.ChangeSiteAddress): a connect handler that read the site before the change and writes its row
		// * afterwards, and a visit accepted seconds earlier by a server of the build before this one, while a
		// * release rolls out.
		from, changed, err := store.ChangeSiteAddress(done, site.ID, answer.Host)
		taken := errors.Is(err, database.ErrSiteAddressTaken)
		if err != nil && !taken {
			giveBack()
			slog.Error("site address change: the statement failed", "error", err, "siteID", site.ID)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to change the address"})
			return
		}
		if !changed {
			giveBack()
			// * Something came in between the verdict and the change. The verdict is read again, on the row as it
			// * is now, and that is the answer: "locked" for a first visit, "attached" for a new connection, "same"
			// * when another change to this address came first, and for an address somebody took, whose it is
			// * ("yours", "pending_deletion" or "taken"). On the request's own context: with nobody left to
			// * answer, there is nothing to read it for.
			fresh, err := store.GetSiteByID(ctx, site.ID)
			if err != nil {
				slog.Error("site address change: the site could not be read again", "error", err, "siteID", site.ID)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to change the address"})
				return
			}
			if fresh == nil || fresh.DeletedAt != nil {
				c.JSON(http.StatusNotFound, gin.H{"error": "Site not found"})
				return
			}
			again, err := siteAddressVerdict(c, store, fresh, orgID, typed)
			switch {
			case err == nil && again.Change != "ok":
				refuse(c, again)
			case err == nil && taken:
				// * The table's own rule refused the address, and whoever held it is gone again by this reading.
				// * Taken is what the statement met.
				again.Change = "taken"
				refuse(c, again)
			default:
				// * No row changed and nothing says why: a fault, said as one, never as a change.
				slog.Error("site address change: no row changed and the verdict gives no reason", "error", err, "siteID", site.ID)
				c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to change the address"})
			}
			return
		}

		// * What described the old address in the database went with the change, in its own transaction: the picture,
		// * the performance checks, the dropped-visit counts, the default uptime monitor. Two steps are left, and
		// * neither undoes the change when it fails. In Redis: the install check's kept result, which no reader shows
		// * for another address than the site's anyway (installCheckFor), and the minute's hold on marking the site
		// * verified, which runs out by itself. And the audit row, a record of what happened, never a condition for it.
		// * Both on the context the change ran on: the address IS changed by now, whoever still listens.
		// *
		// * 🔴 The record first, and each step with a time of its own (siteAddressAfterTimeout says what really ends
		// * each). The record is the one of the two that cannot be made up for later, and Redis is the one that can
		// * stall: with the delete first and one time for both, a Redis that did not answer used the time up, the
		// * audit write then found it already run out, and the change was left with no record. It is the ORDER that
		// * holds this (TestSiteAddress_ARedisThatStallsDoesNotCostTheAuditRow).
		// *
		// * What the order does not cover: the audit row is a statement of its own AFTER the change has committed,
		// * as every audit row of this API is. A database that pauses for three seconds right then, or a process
		// * that ends between the two, leaves the change without its record (the security review, 5.11).
		// *
		// * from is the address the change itself replaced, read under its lock: the site as this request read it
		// * at the start may have been changed once more since.
		auditCtx, cancelAudit := context.WithTimeout(done, siteAddressAfterTimeout)
		defer cancelAudit()
		if err := store.InsertAuditLog(auditCtx, orgID, auditActorID(c), nil, "site_address_changed", "site", map[string]string{
			"site_id": site.ID,
			"from":    from,
			"to":      answer.Host,
		}); err != nil {
			slog.Error("audit log write failed", "error", err, "action", "site_address_changed", "siteID", site.ID)
		}
		clearCtx, cancelClear := context.WithTimeout(done, siteAddressAfterTimeout)
		defer cancelClear()
		if err := rdb.Del(clearCtx, installCheckKeyPrefix+site.ID, siteVerifyKey(site.ID)).Err(); err != nil {
			slog.Error("site address change: clearing the install check failed", "error", err, "siteID", site.ID)
		}
		// * The change deleted the site's picture with what described the old address. The picture of the new one
		// * is asked for now, drawn apart from this request; its write checks the site still has that address.
		pictures.AskPicture(ctx, orgID, site, answer.Host)
		metrics.SiteAddressTotal.WithLabelValues("change", "ok").Inc()
		c.JSON(http.StatusOK, answer)
	}
}
