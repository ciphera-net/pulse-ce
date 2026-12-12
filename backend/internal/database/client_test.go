package database

import (
	"context"
	"errors"
	"testing"

	"github.com/ciphera/pulse-backend/internal/config"
)

// NewTestClient must never reach a network: on an operator's machine localhost:5432 is often a
// port-forward to the production primary (02-10-2026: 8 failed "test" logins on postgres-main-1
// from local unit-test runs). The error must be the connector's own, which no dial can produce.
func TestNewTestClientNeverDials(t *testing.T) {
	c := NewTestClient()
	if err := c.GetDB().PingContext(context.Background()); !errors.Is(err, ErrNoTestDatabase) {
		t.Fatalf("Ping = %v, want ErrNoTestDatabase (no dial)", err)
	}
	var one int
	err := c.GetDB().QueryRowContext(context.Background(), "SELECT 1").Scan(&one)
	if !errors.Is(err, ErrNoTestDatabase) {
		t.Fatalf("QueryRow = %v, want ErrNoTestDatabase (no dial)", err)
	}
}

func TestNewClient_EmptyDatabaseURL_ReturnsError(t *testing.T) {
	cfg := &config.Config{DatabaseURL: ""}
	client, err := NewClient(cfg)
	if err == nil {
		t.Fatal("expected error when DATABASE_URL is empty")
	}
	if client != nil {
		t.Fatal("expected nil client")
	}
}

func TestNewClient_InvalidURL_ReturnsError(t *testing.T) {
	cfg := &config.Config{DatabaseURL: "postgres://invalid:5432/nonexistent?sslmode=disable"}
	client, err := NewClient(cfg)
	if err == nil {
		t.Fatal("expected error for invalid connection")
	}
	if client != nil {
		t.Fatal("expected nil client")
	}
}

func TestClient_HealthCheck_Integration(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping database integration test in short mode")
	}
	cfg, err := config.Load()
	if err != nil {
		t.Skip("config load failed (missing .env):", err)
	}
	if cfg.DatabaseURL == "" {
		t.Skip("DATABASE_URL not set, skipping integration test")
	}
	client, err := NewClient(cfg)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer client.Close()
	ctx := context.Background()
	if err := client.HealthCheck(ctx); err != nil {
		t.Errorf("HealthCheck: %v", err)
	}
}
