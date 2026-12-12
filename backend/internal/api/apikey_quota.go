package api

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/plans"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

// * Shape weights. A flat request count is the wrong unit for an analytics API:
// * "yesterday's visitor total" and "a year, hourly, across six dimensions" are
// * both one request and are not remotely the same load.
const (
	shapeWeightAggregate  = 1
	shapeWeightTimeseries = 2
	shapeWeightBreakdown  = 3
	shapeWeightExport     = 20

	// * Any filter multiplies the cost: filtered queries miss the dashboard cache
	// * and hit Postgres directly, which is the expensive path.
	filteredMultiplier = 5

	// * Flat burst ceiling on every tier, independent of the monthly budget. The
	// * monthly figure bounds total spend; this bounds instantaneous DB pressure,
	// * which is what actually takes the service down.
	burstUnitsPerSecond = 60

	// * One leaked key must not be able to consume the whole organization's
	// * allowance before anyone notices.
	perKeyShareOfOrgBudget = 0.5
)

// * QuotaCost describes the shape of a request for pricing.
type QuotaCost struct {
	Days        int
	Dimensions  int
	ShapeWeight int
	Filtered    bool
}

// * Units prices a request.
// *
// *   cost = ceil(days/7) × (1 + dimensions) × shape_weight × (filtered ? 5 : 1)
// *
// * Rounded up and floored at 1 so no request is ever free — an unpriced request
// * is an unmetered one, and a loop of them is exactly the abuse the budget exists
// * to bound.
func (q QuotaCost) Units() int64 {
	weeks := int(math.Ceil(float64(q.Days) / 7.0))
	if weeks < 1 {
		weeks = 1
	}
	weight := q.ShapeWeight
	if weight < 1 {
		weight = 1
	}
	cost := int64(weeks) * int64(1+q.Dimensions) * int64(weight)
	if q.Filtered {
		cost *= filteredMultiplier
	}
	if cost < 1 {
		cost = 1
	}
	return cost
}

// * QuotaStore is the slice of the database client the quota middleware needs.
type QuotaStore interface {
	GetOrganizationBilling(ctx context.Context, orgID string) (*database.OrganizationBilling, error)
}

// * quotaMonthKey scopes the counter to a calendar month in UTC. Using a fixed key
// * per month rather than a rolling window means a customer can reason about their
// * budget ("resets on the 1st") without querying us.
func quotaMonthKey(prefix, id string, now time.Time) string {
	return fmt.Sprintf("pulse:apiquota:%s:%s:%s", prefix, id, now.UTC().Format("2006-01"))
}

func quotaBurstKey(keyID string, now time.Time) string {
	return fmt.Sprintf("pulse:apiburst:%s:%d", keyID, now.Unix())
}

// * APIKeyQuotaMiddleware meters and enforces the per-plan API budget.
// *
// * Charges the request's cost BEFORE running it — a request that would exceed the
// * budget must not execute first and be billed afterwards. Costs are estimated
// * from the request shape, which is knowable up front precisely because this is a
// * REST surface with the shape in the path and params; a POST /query body would
// * make this close to impossible, which is one of the reasons the design is REST.
func APIKeyQuotaMiddleware(rdb *redis.Client, store QuotaStore, cost func(*gin.Context) QuotaCost) gin.HandlerFunc {
	if rdb == nil {
		// * Fail CLOSED. Without Redis there is no metering, and an unmetered
		// * public API against a shared Postgres is exactly the failure mode the
		// * budget exists to prevent. A session-based dashboard degrading to
		// * unmetered is survivable; a credential-based bulk-read surface is not.
		slog.Error("redis unavailable — API key surface disabled")
		return func(c *gin.Context) {
			c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{
				"error": gin.H{
					"type":    "server_error",
					"code":    "quota_unavailable",
					"message": "The API is temporarily unavailable. Please retry shortly.",
				},
			})
		}
	}

	return func(c *gin.Context) {
		key, ok := APIKeyFromContext(c)
		if !ok {
			unauthorized(c)
			return
		}

		r := ChargeQuota(c.Request.Context(), rdb, store, APIKeyPrincipal(key), cost(c).Units(), time.Now())
		if r.Unavailable {
			c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{
				"error": gin.H{"type": "server_error", "code": "quota_unavailable", "message": "The API is temporarily unavailable. Please retry shortly."},
			})
			return
		}
		if !r.Allowed {
			quotaExceeded(c, r.Code, r.Message, r.Limit, r.Remaining, r.RetryAfter)
			return
		}

		c.Header("X-RateLimit-Limit", strconv.FormatInt(r.Limit, 10))
		c.Header("X-RateLimit-Remaining", strconv.FormatInt(r.Remaining, 10))
		c.Header("X-RateLimit-Reset", strconv.FormatInt(r.Reset, 10))
		c.Set("apiQuotaUnits", r.Units)

		c.Next()
	}
}

// * QuotaResult is one metering decision, independent of the transport.
type QuotaResult struct {
	Allowed     bool
	Unavailable bool // the meter itself failed: refuse, never serve unmetered
	Code        string
	Message     string
	Units       int64
	Limit       int64
	Remaining   int64
	RetryAfter  int64
	Reset       int64 // unix seconds
}

// * ChargeQuota meters one request for a principal: burst first, then the
// * organization's monthly budget, then the credential's own share of it.
// *
// * The decision APIKeyQuotaMiddleware has always made, lifted out of gin so an
// * MCP tool — one POST, priced per tool from its parsed arguments — is metered
// * by the SAME budget with the SAME rules (MCP design §4.4). An API key keeps
// * its existing Redis keys, so a key used over REST and over /mcp draws from
// * one meter; an OAuth grant gets its own share and burst under a "grant"
// * prefix, exactly as a key does.
func ChargeQuota(ctx context.Context, rdb *redis.Client, store QuotaStore, p Principal, units int64, now time.Time) QuotaResult {
	if rdb == nil {
		return QuotaResult{Unavailable: true, Code: "quota_unavailable"}
	}
	orgID := p.OrganizationID()

	billing, err := store.GetOrganizationBilling(ctx, orgID)
	planID := "free"
	if err != nil {
		// * Unknown plan gets the smallest budget rather than the largest —
		// * a billing lookup failure must not become an unmetered request.
		slog.Warn("api quota: billing lookup failed, defaulting to free budget",
			"organization_id", orgID, "error", err)
	} else if billing != nil && billing.PlanID != "" {
		planID = billing.PlanID
	}

	monthlyBudget := plans.APIUnitsPerMonth(planID)
	perCredentialBudget := int64(float64(monthlyBudget) * perKeyShareOfOrgBudget)

	credPrefix, burstKey := "key", quotaBurstKey(p.ID(), now)
	noun := "key"
	if p.Kind() == PrincipalMCPGrant {
		credPrefix, burstKey = "grant", quotaBurstKey("grant:"+p.ID(), now)
		noun = "connection"
	}

	// * Burst first: it is the cheap check and the one protecting the database.
	burst, err := rdb.Incr(ctx, burstKey).Result()
	if err == nil {
		rdb.Expire(ctx, burstKey, 2*time.Second)
		if burst > burstUnitsPerSecond {
			return QuotaResult{Code: "burst_limit_exceeded",
				Message: fmt.Sprintf("Too many requests. This %s is limited to %d units per second.", noun, burstUnitsPerSecond),
				Units:   units, Limit: monthlyBudget, Remaining: 0, RetryAfter: 1}
		}
	}

	orgKey := quotaMonthKey("org", orgID, now)
	credKey := quotaMonthKey(credPrefix, p.ID(), now)

	orgUsed, err := rdb.IncrBy(ctx, orgKey, units).Result()
	if err != nil {
		slog.Error("api quota: org counter failed", "error", err)
		return QuotaResult{Unavailable: true, Code: "quota_unavailable"}
	}
	// * Expire slightly past month end so a counter cannot outlive its window.
	rdb.Expire(ctx, orgKey, 35*24*time.Hour)

	credUsed, _ := rdb.IncrBy(ctx, credKey, units).Result()
	rdb.Expire(ctx, credKey, 35*24*time.Hour)

	remaining := monthlyBudget - orgUsed
	if remaining < 0 {
		remaining = 0
	}
	res := QuotaResult{Units: units, Limit: monthlyBudget, Remaining: remaining,
		Reset: now.Unix() + secondsUntilNextMonth(now)}

	if orgUsed > monthlyBudget {
		res.Code = "monthly_quota_exceeded"
		res.Message = fmt.Sprintf("All %d API units for this month are used. The budget resets on the 1st.", monthlyBudget)
		res.RetryAfter = secondsUntilNextMonth(now)
		return res
	}
	if credUsed > perCredentialBudget {
		if p.Kind() == PrincipalMCPGrant {
			res.Code = "connection_quota_exceeded"
			res.Message = fmt.Sprintf("This connection has used its share (%d units) of the monthly budget. Other connections and keys are unaffected.", perCredentialBudget)
		} else {
			res.Code = "key_quota_exceeded"
			res.Message = fmt.Sprintf("This key has used its share (%d units) of the monthly budget. Other keys are unaffected.", perCredentialBudget)
		}
		res.RetryAfter = secondsUntilNextMonth(now)
		return res
	}

	res.Allowed = true
	return res
}

func quotaExceeded(c *gin.Context, code, message string, limit, remaining, retryAfter int64) {
	c.Header("X-RateLimit-Limit", strconv.FormatInt(limit, 10))
	c.Header("X-RateLimit-Remaining", strconv.FormatInt(remaining, 10))
	c.Header("Retry-After", strconv.FormatInt(retryAfter, 10))
	c.AbortWithStatusJSON(http.StatusTooManyRequests, gin.H{
		"error": gin.H{
			"type":    "rate_limited",
			"code":    code,
			"message": message,
		},
	})
}

func secondsUntilNextMonth(now time.Time) int64 {
	utc := now.UTC()
	next := time.Date(utc.Year(), utc.Month()+1, 1, 0, 0, 0, 0, time.UTC)
	return int64(next.Sub(utc).Seconds())
}

// * apiQuerySem bounds how much database work the key surface can have in flight.
// *
// * Deliberately NOT globalQuerySem. That semaphore has 45 slots against a
// * 60-connection pool and is shared by every dashboard request; when it saturates,
// * waiters block on the 8s query timeout and surface as 500s. Sharing it would
// * mean an abusive ETL loop takes out everyone's dashboard rather than being
// * throttled — the failure lands on the wrong people.
// *
// * 8 slots leaves the interactive path its headroom. API traffic is a background
// * concern by nature: a warehouse sync waiting a moment is fine, a dashboard
// * returning 500 is not.
var apiQuerySem = make(chan struct{}, 8)

// * APIKeyConcurrencyMiddleware acquires a slot for the duration of the request.
// * On saturation it returns 503 with Retry-After rather than queueing without
// * bound — a caller told to come back is a caller that can back off, whereas one
// * left waiting eventually times out with no idea why.
func APIKeyConcurrencyMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		select {
		case apiQuerySem <- struct{}{}:
			defer func() { <-apiQuerySem }()
			c.Next()
		case <-time.After(2 * time.Second):
			c.Header("Retry-After", "5")
			c.AbortWithStatusJSON(http.StatusServiceUnavailable, gin.H{
				"error": gin.H{
					"type":    "server_error",
					"code":    "api_busy",
					"message": "The API is busy. Retry in a few seconds.",
				},
			})
		}
	}
}

// * ExportQuotaCost prices an export request. Exports are the heaviest shape on
// * the surface — an unbounded scan the customer then reconciles against — so they
// * carry the largest weight.
// *
// * It prices what each export ACTUALLY does, read from the parameters the
// * handler accepts (PULSE-33). This used to read the legacy `filters` parameter,
// * which the pages export refuses with a 400, while the accepted repeated
// * `filter=` never counted — so every real filtered export was priced as
// * unfiltered with no dimensions, at least ×5 under the published formula.
func ExportQuotaCost(c *gin.Context) QuotaCost {
	cost := QuotaCost{Days: exportDays(c), ShapeWeight: shapeWeightExport}

	// * Only the pages export honours filters. The daily export ignores
	// * `filter=` entirely (it queries the whole site), so charging it the
	// * filtered multiplier would bill for work that never happens.
	if c.FullPath() == "/api/public/v1/sites/:id/export/pages" {
		cost.Dimensions, cost.Filtered = publicFilterShape(c)
	}
	return cost
}

// * exportDays is the span an export covers. Both exports require from/to and
// * INCLUDE the `to` day (parseDateRangeExport), so from=to is one day, not
// * zero — counting to−from priced a one-day export as the 30-day fallback and
// * under-priced every range that ends one day past a whole week. The fallback
// * still covers a missing or unusable range, which the handler then refuses.
func exportDays(c *gin.Context) int {
	const fallback = 30
	from, to := c.Query("from"), c.Query("to")
	if from == "" || to == "" {
		return fallback
	}
	start, err1 := time.Parse("2006-01-02", from)
	end, err2 := time.Parse("2006-01-02", to)
	if err1 != nil || err2 != nil || end.Before(start) {
		return fallback
	}
	return int(end.Sub(start).Hours()/24) + 1
}

// * publicFilterShape reads the public filter syntax the way every priced route
// * must: repeated `filter=dim==value`, counted by DISTINCT dimension. Pricing
// * runs before validation, so a malformed expression simply does not count —
// * the handler refuses it with a 400 anyway.
func publicFilterShape(c *gin.Context) (dimensions int, filtered bool) {
	return PublicFilterShape(c.QueryArray("filter"))
}

// * PublicFilterShape prices plain filter expressions by the same rule.
func PublicFilterShape(filters []string) (dimensions int, filtered bool) {
	seen := map[string]bool{}
	for _, expr := range filters {
		if dim, _, _, ok := splitFilterExpr(expr); ok {
			seen[dim] = true
		}
	}
	return len(seen), len(filters) > 0
}

// * UsageStore is the slice of the database client the usage recorder needs.
type UsageStore interface {
	InsertAPIKeyUsage(ctx context.Context, u *database.APIKeyUsage) error
}

// * APIKeyUsageMiddleware records what each key actually read.
// *
// * Without this the table added in migration 113 stays empty and the question it
// * exists to answer — "our key leaked, what was pulled with it?" — has no answer,
// * which under GDPR Art. 33 is a breach we could not scope. PrivacyLogger redacts
// * IPs by design and org_audit_log covers only mutations, so there is no fallback
// * trail to reconstruct from.
// *
// * Records the ROUTE TEMPLATE, never the raw path: c.FullPath() yields
// * "/api/public/v1/sites/:id/export/daily" rather than a URL carrying real IDs and
// * a query string. Putting request URLs in a second store is how a credential
// * leaks twice.
// *
// * Written after the response, on a detached context, and failures are logged and
// * swallowed — a forensic record must never turn a customer's successful request
// * into a failed one.
func APIKeyUsageMiddleware(store UsageStore) gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Next()

		key, ok := APIKeyFromContext(c)
		if !ok {
			// * Authentication failed, so there is no key to attribute this to.
			return
		}

		var siteID *string
		if id := c.Param("id"); id != "" {
			siteID = &id
		}
		var cost *int
		if v, exists := c.Get("apiQuotaUnits"); exists {
			if units, ok := v.(int64); ok {
				u := int(units)
				cost = &u
			}
		}

		keyID := key.ID
		usage := &database.APIKeyUsage{
			APIKeyID:       &keyID,
			OrganizationID: key.OrganizationID,
			SiteID:         siteID,
			Endpoint:       c.FullPath(),
			Status:         c.Writer.Status(),
			CostUnits:      cost,
		}

		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if err := store.InsertAPIKeyUsage(ctx, usage); err != nil {
				slog.Warn("failed to record api key usage",
					"api_key_id", keyID, "endpoint", usage.Endpoint, "error", err)
			}
		}()
	}
}
