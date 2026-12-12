package sitescan

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestRunnerScan(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/scan" || r.Header.Get("Authorization") != "Bearer scan-token" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body struct {
			URL     string   `json:"url"`
			Globals []string `json:"globals"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if len(body.Globals) != len(Globals()) {
			w.WriteHeader(http.StatusTeapot)
			return
		}
		switch body.URL {
		case "https://busy.example.com/":
			w.WriteHeader(http.StatusServiceUnavailable)
		case "https://refused.example.com/":
			w.WriteHeader(http.StatusBadRequest)
		case "https://broken.example.com/":
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"error":"chrome died"}`))
		default:
			_, _ = w.Write([]byte(`{"evidence":{"page":{"status":200},"requests":[],"cookies":[{"name":"a‮b","domain":"example.com","expires":-1}]}}`))
		}
	}))
	defer srv.Close()

	r := NewRunner(srv.URL+"/", "scan-token")
	r.backoff = 10 * time.Millisecond
	ev, err := r.Scan(context.Background(), "https://example.com/")
	if err != nil || ev.Page.Status != 200 || ev.Cookies[0].Name != "ab" {
		t.Fatalf("scan = %+v, %v (and the evidence is cleaned on the way in)", ev, err)
	}
	if _, err := r.Scan(context.Background(), "https://refused.example.com/"); !errors.Is(err, ErrRefused) {
		t.Errorf("400 = %v, want ErrRefused", err)
	}
	if _, err := r.Scan(context.Background(), "https://broken.example.com/"); err == nil || errors.Is(err, ErrBusy) {
		t.Errorf("502 = %v, want a plain error", err)
	}
	// A full queue is retried while the deadline leaves room for a scan, then ErrBusy.
	calls.Store(0)
	ctx, cancel := context.WithTimeout(context.Background(), scanRoom+50*time.Millisecond)
	defer cancel()
	if _, err := r.Scan(ctx, "https://busy.example.com/"); !errors.Is(err, ErrBusy) {
		t.Errorf("503 = %v, want ErrBusy", err)
	}
	if calls.Load() < 2 {
		t.Errorf("busy was tried %d times, want a retry", calls.Load())
	}
	if NewRunner("", "x") != nil {
		t.Error("no URL must mean no runner")
	}
}
