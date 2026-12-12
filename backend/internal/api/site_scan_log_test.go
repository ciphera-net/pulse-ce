//go:build !community

package api

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"strings"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"

	"github.com/ciphera/pulse-backend/internal/features/featurestest"
)

// slowResolver answers every lookup with a lookup that ran out of time, an error that is not "no such host".
type slowResolver struct{}

func (slowResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	return nil, &net.DNSError{Err: "i/o timeout", Name: host, IsTimeout: true}
}

// The public site scan's log lines name the scan by its own id and a failure by its class, never the host somebody
// typed (R90, 10-12-2026): the resolver's error text names it too.
//
// MUTATION CHECK: put the host back on "site scan finished" or log the resolver's error and the address goes red; drop
// the scan's id and the id goes red.
func TestSiteScanLogsNameTheScanNotTheHost(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	e := newSSEnv(t)
	e.scanner.err = errors.New("navigation failed: net::ERR_NAME_NOT_RESOLVED at https://example.com/")
	code, st, _ := e.post(t, "example.com", "good")
	if code != 202 || st.ID == "" {
		t.Fatalf("start: %d %+v", code, st)
	}
	e.waitDone(t, st.ID)
	line := logs.String()
	if !strings.Contains(line, `"msg":"site scan finished"`) || !strings.Contains(line, `"scanID":"`+st.ID+`"`) {
		t.Errorf("the finished line does not name the scan: %s", line)
	}
	if strings.Contains(line, "example.com") || strings.Contains(line, `"host"`) {
		t.Errorf("a line names the host: %s", line)
	}

	logs.Reset()
	gin.SetMode(gin.TestMode)
	mr := miniredis.RunT(t)
	r := gin.New()
	if !MountSiteScan(r, featurestest.New(), redis.NewClient(&redis.Options{Addr: mr.Addr()}), &ssScanner{}, &ssCaptcha{score: 80},
		slowResolver{}, func(c *gin.Context) { c.Next() }) {
		t.Fatal("routes not mounted")
	}
	slow := &ssEnv{r: r, mr: mr}
	if code, _, _ := slow.post(t, "slow-secret-site.com", "good"); code != 422 {
		t.Fatalf("a host whose lookup ran out of time: %d, want 422", code)
	}
	line = logs.String()
	if !strings.Contains(line, `"msg":"site scan: resolving failed"`) || !strings.Contains(line, `"cause":"dns"`) {
		t.Errorf("the resolving line lacks its class: %s", line)
	}
	if strings.Contains(line, "secret-site") {
		t.Errorf("the resolving line names the host: %s", line)
	}
}
