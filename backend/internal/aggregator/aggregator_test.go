package aggregator

import (
	"context"
	"testing"
	"time"

	"github.com/ciphera/pulse-backend/internal/config"
	"github.com/ciphera/pulse-backend/internal/database"
)

func TestNewAggregator(t *testing.T) {
	var db *database.Client
	interval := 5 * time.Minute
	agg := NewAggregator(db, interval)
	if agg == nil {
		t.Fatal("NewAggregator returned nil")
	}
	if agg.interval != interval {
		t.Errorf("interval = %v, want %v", agg.interval, interval)
	}
	if agg.db != db {
		t.Errorf("db not set correctly")
	}
}

func TestAggregator_Start_ExitsOnContextCancel(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping aggregator Start test in short mode (requires DB)")
	}
	cfg, err := config.Load()
	if err != nil {
		t.Skip("config not available:", err)
	}
	if cfg.DatabaseURL == "" {
		t.Skip("DATABASE_URL not set")
	}
	client, err := database.NewClient(cfg)
	if err != nil {
		t.Skip("database not available:", err)
	}
	defer client.Close()

	agg := NewAggregator(client, time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	done := make(chan struct{})
	go func() {
		agg.Start(ctx)
		close(done)
	}()

	select {
	case <-done:
		return
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not exit after context cancel")
	}
}
