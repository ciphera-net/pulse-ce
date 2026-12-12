package api

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/database"
)

// The last good copy served through a failed lookup is logged by its site's id, never by the address the event
// claimed (R90, 10-12-2026).
//
// MUTATION CHECK: log the claimed domain again and the address goes red; drop the copy's id and the id goes red.
func TestSiteDomainCacheLogsTheCopysSiteNotTheAddress(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	now := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	store := &countingSiteStore{site: &database.Site{ID: "s1", Domain: "shop.secret-site.example", FirstEventAt: visitedAt}}
	c := newTestSiteCache(store, &now)
	if _, err := c.GetSiteForIngestDomain(context.Background(), "shop.secret-site.example"); err != nil {
		t.Fatal(err)
	}
	store.err = errors.New("get site by domain: context deadline exceeded")
	now = now.Add(time.Minute)
	if got, err := c.GetSiteForIngestDomain(context.Background(), "shop.secret-site.example"); err != nil || got == nil {
		t.Fatalf("within maxStale: %v, %v; want the last good copy", got, err)
	}
	line := logs.String()
	if !strings.Contains(line, `"msg":"site lookup failed; serving the last good copy"`) || !strings.Contains(line, `"siteID":"s1"`) {
		t.Errorf("the line does not name the copy's site: %s", line)
	}
	if strings.Contains(line, "secret-site") || strings.Contains(line, `"domain"`) {
		t.Errorf("the line names the address: %s", line)
	}
}
