package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/plans"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

type stubBilling struct {
	plan string
	err  error
}

func (s stubBilling) GetOrganizationBilling(context.Context, string) (*database.OrganizationBilling, error) {
	if s.err != nil {
		return nil, s.err
	}
	return &database.OrganizationBilling{PlanID: s.plan}, nil
}

// stubGrantPrincipal stands in for an MCP OAuth grant: a second principal kind
// that must meter separately from keys but share the organization's budget.
type stubGrantPrincipal struct{ id, org string }

func (g stubGrantPrincipal) OrganizationID() string  { return g.org }
func (g stubGrantPrincipal) CanReadSite(string) bool { return true }
func (g stubGrantPrincipal) Kind() string            { return PrincipalMCPGrant }
func (g stubGrantPrincipal) ID() string              { return g.id }
func (g stubGrantPrincipal) ExpiresAt() time.Time    { return time.Now().Add(time.Hour) }

func quotaRedis(t *testing.T) (*miniredis.Miniredis, *redis.Client) {
	t.Helper()
	mr := miniredis.RunT(t)
	return mr, redis.NewClient(&redis.Options{Addr: mr.Addr()})
}

var quotaNow = time.Date(2026, 9, 24, 12, 0, 0, 0, time.UTC)

// * The REST meter's Redis key NAMES are part of its state: counters already
// * running in production this month live under them. A key metered through
// * ChargeQuota must keep landing on exactly those names, or a deploy would
// * hand every key a fresh budget mid-month.
func TestChargeQuotaKeepsTheAPIKeyMeterNames(t *testing.T) {
	mr, rdb := quotaRedis(t)
	key := liveKey()

	r := ChargeQuota(context.Background(), rdb, stubBilling{plan: "free"}, APIKeyPrincipal(key), 7, quotaNow)
	if !r.Allowed {
		t.Fatalf("refused: %+v", r)
	}
	for name, want := range map[string]string{
		"pulse:apiquota:org:" + key.OrganizationID + ":2026-09": "7",
		"pulse:apiquota:key:" + key.ID + ":2026-09":             "7",
	} {
		if got, _ := mr.Get(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
	if got, _ := mr.Get(quotaBurstKey(key.ID, quotaNow)); got != "1" {
		t.Errorf("burst counter not on the legacy key name (got %q)", got)
	}
	if r.Limit != plans.APIUnitsPerMonth("free") || r.Remaining != plans.APIUnitsPerMonth("free")-7 {
		t.Errorf("limit/remaining = %d/%d", r.Limit, r.Remaining)
	}
}

// * A grant meters under its own prefix and burst bucket, and SHARES the
// * organization's monthly budget with the org's keys (MCP design §4.4).
func TestChargeQuotaMetersAGrantSeparatelyButSharesTheOrgBudget(t *testing.T) {
	mr, rdb := quotaRedis(t)
	key := liveKey()
	grant := stubGrantPrincipal{id: "g-1", org: key.OrganizationID}

	ChargeQuota(context.Background(), rdb, stubBilling{plan: "free"}, APIKeyPrincipal(key), 10, quotaNow)
	r := ChargeQuota(context.Background(), rdb, stubBilling{plan: "free"}, grant, 5, quotaNow)
	if !r.Allowed {
		t.Fatalf("grant refused: %+v", r)
	}
	if got, _ := mr.Get("pulse:apiquota:grant:g-1:2026-09"); got != "5" {
		t.Errorf("grant meter = %q, want 5", got)
	}
	if got, _ := mr.Get("pulse:apiquota:org:" + key.OrganizationID + ":2026-09"); got != "15" {
		t.Errorf("org meter = %q, want 15 (key 10 + grant 5)", got)
	}
	if !mr.Exists(quotaBurstKey("grant:g-1", quotaNow)) || !strings.HasPrefix(quotaBurstKey("grant:g-1", quotaNow), "pulse:apiburst:grant:g-1:") {
		t.Error("grant has no burst bucket of its own")
	}
}

func TestChargeQuotaRefusals(t *testing.T) {
	budget := plans.APIUnitsPerMonth("free")
	share := int64(float64(budget) * perKeyShareOfOrgBudget)

	t.Run("burst", func(t *testing.T) {
		_, rdb := quotaRedis(t)
		p := APIKeyPrincipal(liveKey())
		var r QuotaResult
		for i := 0; i <= burstUnitsPerSecond; i++ {
			r = ChargeQuota(context.Background(), rdb, stubBilling{plan: "free"}, p, 1, quotaNow)
		}
		if r.Allowed || r.Code != "burst_limit_exceeded" || r.RetryAfter != 1 {
			t.Errorf("61st request in one second: %+v", r)
		}
	})

	t.Run("key share", func(t *testing.T) {
		_, rdb := quotaRedis(t)
		r := ChargeQuota(context.Background(), rdb, stubBilling{plan: "free"}, APIKeyPrincipal(liveKey()), share+1, quotaNow)
		if r.Allowed || r.Code != "key_quota_exceeded" || !strings.Contains(r.Message, "This key") {
			t.Errorf("over the key share: %+v", r)
		}
	})

	t.Run("connection share", func(t *testing.T) {
		_, rdb := quotaRedis(t)
		r := ChargeQuota(context.Background(), rdb, stubBilling{plan: "free"}, stubGrantPrincipal{id: "g", org: testOrgA}, share+1, quotaNow)
		if r.Allowed || r.Code != "connection_quota_exceeded" || !strings.Contains(r.Message, "connection") {
			t.Errorf("over the connection share: %+v", r)
		}
	})

	t.Run("organization budget", func(t *testing.T) {
		mr, rdb := quotaRedis(t)
		mr.Set("pulse:apiquota:org:"+testOrgA+":2026-09", "10000")
		r := ChargeQuota(context.Background(), rdb, stubBilling{plan: "free"}, APIKeyPrincipal(liveKey()), 1, quotaNow)
		if r.Allowed || r.Code != "monthly_quota_exceeded" || r.Remaining != 0 {
			t.Errorf("over the org budget: %+v", r)
		}
	})

	t.Run("billing lookup failure gets the smallest budget", func(t *testing.T) {
		_, rdb := quotaRedis(t)
		r := ChargeQuota(context.Background(), rdb, stubBilling{err: errors.New("db down")}, APIKeyPrincipal(liveKey()), 1, quotaNow)
		if !r.Allowed || r.Limit != budget {
			t.Errorf("billing failure: %+v", r)
		}
	})

	t.Run("no redis fails closed", func(t *testing.T) {
		r := ChargeQuota(context.Background(), nil, stubBilling{plan: "free"}, APIKeyPrincipal(liveKey()), 1, quotaNow)
		if r.Allowed || !r.Unavailable {
			t.Errorf("nil redis must refuse: %+v", r)
		}
	})

	t.Run("redis down fails closed", func(t *testing.T) {
		mr, rdb := quotaRedis(t)
		mr.Close()
		r := ChargeQuota(context.Background(), rdb, stubBilling{plan: "free"}, APIKeyPrincipal(liveKey()), 1, quotaNow)
		if r.Allowed || !r.Unavailable {
			t.Errorf("unreachable redis must refuse: %+v", r)
		}
	})
}

// * The REST middleware now delegates to ChargeQuota; its wire behaviour —
// * headers on success, the 429 envelope and Retry-After on refusal — must be
// * what it always was.
func TestAPIKeyQuotaMiddlewareWireBehaviourIsUnchanged(t *testing.T) {
	gin.SetMode(gin.TestMode)
	mr, rdb := quotaRedis(t)
	r := gin.New()
	g := r.Group("/api/public/v1")
	g.Use(APIKeyAuthMiddleware(&mockAPIKeyStore{key: liveKey()}), APIKeyQuotaMiddleware(rdb, stubBilling{plan: "free"}, PublicV1QuotaCost))
	g.GET("/me", func(c *gin.Context) {
		units, _ := c.Get("apiQuotaUnits")
		c.JSON(http.StatusOK, gin.H{"units": units})
	})

	rec := callAuthed(t, r, "/api/public/v1/me")
	if rec.Code != http.StatusOK || rec.Header().Get("X-RateLimit-Limit") != "10000" ||
		rec.Header().Get("X-RateLimit-Remaining") != "9999" || rec.Header().Get("X-RateLimit-Reset") == "" ||
		!strings.Contains(rec.Body.String(), `"units":1`) {
		t.Fatalf("success path: %d %v %s", rec.Code, rec.Header(), rec.Body.String())
	}

	mr.Set("pulse:apiquota:org:"+testOrgA+":"+time.Now().UTC().Format("2006-01"), "10000")
	rec = callAuthed(t, r, "/api/public/v1/me")
	if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" ||
		!strings.Contains(rec.Body.String(), `"type":"rate_limited"`) ||
		!strings.Contains(rec.Body.String(), `"code":"monthly_quota_exceeded"`) {
		t.Fatalf("refusal path: %d %v %s", rec.Code, rec.Header(), rec.Body.String())
	}

	// * Redis gone mid-life: 503 quota_unavailable, never an unmetered 200.
	mr.Close()
	rec = callAuthed(t, r, "/api/public/v1/me")
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"code":"quota_unavailable"`) {
		t.Fatalf("redis down: %d %s", rec.Code, rec.Body.String())
	}
}
