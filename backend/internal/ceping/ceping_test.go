//go:build community

package ceping

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
)

func TestNewer(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"1.2.0", "1.1.9", true}, {"v1.10.0", "1.9.9", true}, {"2.0.0", "v1.99.99", true},
		{"1.1.9", "1.2.0", false}, {"1.2.0", "1.2.0", false}, {"dev", "1.0.0", false}, {"1.0.0", "dev", false},
		{"1.2", "1.1.0", false}, {"", "1.0.0", false},
	} {
		if got := Newer(c.a, c.b); got != c.want {
			t.Errorf("Newer(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

// TestExchange: the check-in carries the install id and the version and nothing else; the answer is checked.
func TestExchange(t *testing.T) {
	var got map[string]any
	var agent string
	answer := `{"latest_version":"1.3.0","security":true,"release_url":"https://github.com/ciphera-net/pulse-ce/releases/tag/v1.3.0"}`
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = nil
		_ = json.Unmarshal(b, &got)
		agent = r.Header.Get("User-Agent")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, answer)
	}))
	defer srv.Close()
	p := New(nil, srv.URL, "1.2.0", nil)
	a, err := p.exchange(context.Background(), "0b8f4e0e-3c1a-4d5e-9f00-112233445566")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got["install_id"] != "0b8f4e0e-3c1a-4d5e-9f00-112233445566" || got["version"] != "1.2.0" {
		t.Errorf("the check-in sent %v; want the install id and the version only", got)
	}
	if agent != "pulse-ce/1.2.0" {
		t.Errorf("User-Agent %q", agent)
	}
	if a.LatestVersion != "1.3.0" || !a.Security || a.ReleaseURL == "" {
		t.Errorf("answer %+v", a)
	}

	if a.ReleaseURL != "https://github.com/ciphera-net/pulse-ce/releases/tag/v1.3.0" {
		t.Errorf("the release page was not kept as sent: %q", a.ReleaseURL)
	}
	// * Only a page of pulse-ce's releases on GitHub is kept (review F4); everything else is dropped, answer kept.
	for _, link := range []string{
		"http://example.com/notes",
		"https://example.com/notes",
		"javascript:alert(1)",
		"http://github.com/ciphera-net/pulse-ce/releases/tag/v1.3.0",
		"https://github.com/someone/pulse-ce/releases/tag/v1.3.0",
		"https://github.com/ciphera-net/pulse-ce/releases/../../../someone/repo",
		"https://github.com/ciphera-net/pulse-ce/releases/%2e%2e/%2e%2e/someone",
		"https://github.com.example.net/ciphera-net/pulse-ce/releases/tag/v1.3.0",
		"https://user@github.com/ciphera-net/pulse-ce/releases/tag/v1.3.0",
		"https://github.com:8443/ciphera-net/pulse-ce/releases/tag/v1.3.0",
		"https://github.com/ciphera-net/pulse-ce/releases/tag/v1.3.0?next=https://example.com",
		"https://github.com/ciphera-net/pulse-ce/releases/tag/v1.3.0#x",
		"https://github.com/ciphera-net/pulse-ce/issues/1",
	} {
		answer = `{"latest_version":"1.3.0","release_url":` + strconv.Quote(link) + `}`
		a, err := p.exchange(context.Background(), "0b8f4e0e-3c1a-4d5e-9f00-112233445566")
		if err != nil || a.ReleaseURL != "" || a.LatestVersion != "1.3.0" {
			t.Errorf("release link %q: kept as %q (%v); want it dropped and the version kept", link, a.ReleaseURL, err)
		}
	}
	answer = `{"latest_version":"1.3.0<script>"}`
	if _, err := p.exchange(context.Background(), "0b8f4e0e-3c1a-4d5e-9f00-112233445566"); err == nil {
		t.Error("an unusable version was accepted")
	}
	answer, status = `{}`, http.StatusServiceUnavailable
	if _, err := p.exchange(context.Background(), "0b8f4e0e-3c1a-4d5e-9f00-112233445566"); err == nil {
		t.Error("a 503 was taken as an answer")
	}
}
