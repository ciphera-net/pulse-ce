package database

import (
	"database/sql"
	"testing"

	_ "github.com/lib/pq"
)

// WriterDB serves the writer's own pool when one is installed and the primary otherwise, and the
// writer's pool carries its limits (writer_pool.go). sql.Open connects lazily, so no database is
// needed here.
func TestWriterDBServesItsOwnPoolAndFallsBackToThePrimary(t *testing.T) {
	primary, err := sql.Open("postgres", "postgres://unused@127.0.0.1:1/unused?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	defer primary.Close()
	c := NewClientFromDB(primary)
	if c.WriterDB() != primary {
		t.Fatal("with no writer pool installed, WriterDB must be the primary pool")
	}

	writer, err := sql.Open("postgres", "postgres://unused@127.0.0.1:1/unused?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	configureWriterPool(writer)
	c.writerPtr.Store(writer)
	if c.WriterDB() != writer {
		t.Fatal("with a writer pool installed, WriterDB must be that pool")
	}
	if got := writer.Stats().MaxOpenConnections; got != WriterPoolMaxOpen {
		t.Fatalf("writer pool MaxOpenConnections = %d, want %d", got, WriterPoolMaxOpen)
	}

	c.writerPtr.Store(nil)
	if c.WriterDB() != primary {
		t.Fatal("after the writer pool is removed, WriterDB must fall back to the primary pool")
	}
	writer.Close()
}
