package distributed

import (
	"testing"

	"github.com/redis/go-redis/v9"
)

func TestDefaultLockConfig(t *testing.T) {
	client := redis.NewClient(&redis.Options{Addr: "localhost:6379"})
	defer client.Close()

	cfg := DefaultLockConfig(client)

	if cfg.Client != client {
		t.Error("Client: expected same client instance")
	}
	if cfg.KeyPrefix != "pulse:distributed:lock" {
		t.Errorf("KeyPrefix: got %q, want %q", cfg.KeyPrefix, "pulse:distributed:lock")
	}
}

func TestNewLock_NilClient(t *testing.T) {
	cfg := LockConfig{
		Client:    nil,
		KeyPrefix: "test",
	}
	_, err := NewLock(cfg)
	if err == nil {
		t.Fatal("NewLock() should fail with nil Redis client")
	}
}

func TestLockConfig_CustomPrefix(t *testing.T) {
	cfg := LockConfig{
		Client:    redis.NewClient(&redis.Options{Addr: "localhost:6379"}),
		KeyPrefix: "myapp:locks",
	}
	defer cfg.Client.Close()
	if cfg.KeyPrefix != "myapp:locks" {
		t.Errorf("KeyPrefix: got %q, want %q", cfg.KeyPrefix, "myapp:locks")
	}
}
