//go:build !community

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
	"github.com/ciphera/pulse-backend/internal/jobs"
	"github.com/ciphera/pulse-backend/internal/notifications"
)

const (
	lifecycleTestDittofeedKey = "dittofeed-key-0123456789abcdef0123456789"
	lifecycleTestWardenKey    = "warden-key-0123456789abcdef0123456789abc"
	lifecycleTestOrg          = "3f0c8f4e-2f6a-4f63-9c1d-7f1a5b2e9d10"
	lifecycleTestSite         = "9b2d7c3a-1e4f-4a5b-8c6d-0e1f2a3b4c5d"
)

// lifecycleRouter mounts the route exactly as main.go does: behind InternalAuthMiddleware and Dittofeed's caller.
func lifecycleRouter(deliver func(context.Context, jobs.LifecycleMessage) (jobs.LifecycleDelivery, error)) *gin.Engine {
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{InternalSecretDittofeed: lifecycleTestDittofeedKey, InternalSecretWarden: lifecycleTestWardenKey}
	r := gin.New()
	g := r.Group("/internal")
	g.Use(InternalAuthMiddleware(cfg))
	g.Group("/lifecycle/v1", RequireInternalCaller("lifecycle", InternalCallerDittofeed)).POST("/messages", LifecycleMessagesHandler(deliver))
	return r
}

func postLifecycle(r *gin.Engine, key, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/internal/lifecycle/v1/messages", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("df-message-id", "df-msg-1")
	if key != "" {
		req.Header.Set("X-Internal-Secret", key)
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestLifecycleMessagesAuth(t *testing.T) {
	called := false
	r := lifecycleRouter(func(context.Context, jobs.LifecycleMessage) (jobs.LifecycleDelivery, error) {
		called = true
		return jobs.LifecycleDelivery{Produced: true}, nil
	})
	body := `{"type":"lifecycle_first_data","workspace_id":"` + lifecycleTestOrg + `"}`
	if w := postLifecycle(r, "", body); w.Code != http.StatusUnauthorized {
		t.Errorf("no key: %d, want 401", w.Code)
	}
	if w := postLifecycle(r, "wrong-key-0123456789abcdef0123456789abcd", body); w.Code != http.StatusUnauthorized {
		t.Errorf("wrong key: %d, want 401", w.Code)
	}
	// * Warden's key authenticates, but it does not open Dittofeed's route.
	if w := postLifecycle(r, lifecycleTestWardenKey, body); w.Code != http.StatusForbidden {
		t.Errorf("another caller's key: %d, want 403", w.Code)
	}
	if called {
		t.Fatal("a refused request reached delivery")
	}
	if w := postLifecycle(r, lifecycleTestDittofeedKey, body); w.Code != http.StatusAccepted || !called {
		t.Errorf("Dittofeed's key: %d (called %v), want 202", w.Code, called)
	}
}

func TestLifecycleMessagesPassesTheMessageThrough(t *testing.T) {
	var got jobs.LifecycleMessage
	r := lifecycleRouter(func(_ context.Context, m jobs.LifecycleMessage) (jobs.LifecycleDelivery, error) {
		got = m
		return jobs.LifecycleDelivery{Skipped: jobs.SkipTooEarly}, nil
	})
	w := postLifecycle(r, lifecycleTestDittofeedKey, `{"type":"lifecycle_install_stalled","workspace_id":"`+lifecycleTestOrg+`","site_id":"`+lifecycleTestSite+`"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("skipped: %d %s, want 200", w.Code, w.Body)
	}
	var resp map[string]string
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp["outcome"] != "skipped" || resp["reason"] != jobs.SkipTooEarly {
		t.Errorf("body = %v", resp)
	}
	if got.Type != notifications.LifecycleInstallStalled || got.OrganizationID != lifecycleTestOrg || got.SiteID != lifecycleTestSite || got.Step != 0 {
		t.Errorf("delivered %+v", got)
	}
}

// A routed message and the probe carry their message_id ({{ tags.triggeringMessageId }}) through to delivery.
func TestLifecycleMessagesPassesTheMessageIDThrough(t *testing.T) {
	var got jobs.LifecycleMessage
	r := lifecycleRouter(func(_ context.Context, m jobs.LifecycleMessage) (jobs.LifecycleDelivery, error) {
		got = m
		return jobs.LifecycleDelivery{Produced: true}, nil
	})
	w := postLifecycle(r, lifecycleTestDittofeedKey, `{"type":"pulse_message","workspace_id":"`+lifecycleTestOrg+`","message_id":"site_import_completed:imp-1"}`)
	if w.Code != http.StatusAccepted || got.Type != jobs.MessageTypeRouted || got.OrganizationID != lifecycleTestOrg ||
		got.MessageID != "site_import_completed:imp-1" {
		t.Errorf("%d, message %+v: want the routed message with its id", w.Code, got)
	}
}

func TestLifecycleMessagesAnswers(t *testing.T) {
	for _, tc := range []struct {
		name   string
		body   string
		result jobs.LifecycleDelivery
		err    error
		want   int
	}{
		{"produced", `{"type":"lifecycle_dormant","workspace_id":"` + lifecycleTestOrg + `"}`, jobs.LifecycleDelivery{Produced: true}, nil, http.StatusAccepted},
		{"a bad message", `{"type":"lifecycle_no_site","workspace_id":"` + lifecycleTestOrg + `","step":3}`, jobs.LifecycleDelivery{}, jobs.ErrLifecycleBadRequest, http.StatusUnprocessableEntity},
		{"an unknown workspace", `{"type":"lifecycle_dormant","workspace_id":"` + lifecycleTestOrg + `"}`, jobs.LifecycleDelivery{}, database.ErrNoSuchWorkspace, http.StatusNotFound},
		{"a failure", `{"type":"lifecycle_dormant","workspace_id":"` + lifecycleTestOrg + `"}`, jobs.LifecycleDelivery{}, errors.New("db down"), http.StatusInternalServerError},
	} {
		r := lifecycleRouter(func(context.Context, jobs.LifecycleMessage) (jobs.LifecycleDelivery, error) { return tc.result, tc.err })
		if w := postLifecycle(r, lifecycleTestDittofeedKey, tc.body); w.Code != tc.want {
			t.Errorf("%s: %d %s, want %d", tc.name, w.Code, w.Body, tc.want)
		}
	}
}

// A template mistake must be a visible refusal, never a silently ignored field: Dittofeed records the refusal.
func TestLifecycleMessagesRefusesMalformedRequests(t *testing.T) {
	called := false
	r := lifecycleRouter(func(context.Context, jobs.LifecycleMessage) (jobs.LifecycleDelivery, error) {
		called = true
		return jobs.LifecycleDelivery{Produced: true}, nil
	})
	for name, body := range map[string]string{
		"not json":          `{`,
		"an unknown field":  `{"type":"lifecycle_dormant","workspace_id":"` + lifecycleTestOrg + `","domain":"example.com"}`,
		"a non-uuid org":    `{"type":"lifecycle_dormant","workspace_id":"org-1"}`,
		"a non-uuid site":   `{"type":"lifecycle_install_stalled","workspace_id":"` + lifecycleTestOrg + `","site_id":"x"}`,
		"a missing org":     `{"type":"lifecycle_dormant"}`,
		"an oversized body": `{"type":"lifecycle_dormant","workspace_id":"` + lifecycleTestOrg + `","site_id":"` + strings.Repeat("a", 5000) + `"}`,
	} {
		if w := postLifecycle(r, lifecycleTestDittofeedKey, body); w.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s: %d, want 422", name, w.Code)
		}
	}
	if called {
		t.Error("a malformed request reached delivery")
	}
}

func TestLifecycleTypeLabelIsAFixedSet(t *testing.T) {
	for _, typ := range []string{"lifecycle_no_site", "lifecycle_first_data", "lifecycle_install_stalled", "lifecycle_install_note", "lifecycle_dormant", "lifecycle_welcome_note", "pulse_message", "latency_probe"} {
		if got := lifecycleTypeLabel(typ); got != typ {
			t.Errorf("%q labelled %q", typ, got)
		}
	}
	for _, typ := range []string{"", "billing_payment_failed", strings.Repeat("x", 300)} {
		if got := lifecycleTypeLabel(typ); got != "other" {
			t.Errorf("%q labelled %q, want other", typ, got)
		}
	}
}
