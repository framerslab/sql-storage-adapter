package resolver_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	storage "github.com/framerslab/sql-storage-adapter/go"
	"github.com/framerslab/sql-storage-adapter/go/resolver"
)

func TestOpenDefaultsToSQLite(t *testing.T) {
	ctx := context.Background()

	adapter, err := resolver.Open(ctx, resolver.OpenOptions{})
	if err != nil {
		t.Fatalf("Open empty options: %v", err)
	}
	defer func() { _ = adapter.Close() }()

	if adapter.Dialect() != storage.DialectSQLite {
		t.Fatalf("Dialect = %q, want sqlite", adapter.Dialect())
	}
	if err := adapter.Ping(ctx); err != nil {
		t.Fatalf("Ping: %v", err)
	}
}

func TestOpenFileSQLiteWithSegment(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "resolved.sqlite3")

	adapter, err := resolver.Open(ctx, resolver.OpenOptions{
		FilePath: dbPath,
		Segment:  "app",
	})
	if err != nil {
		t.Fatalf("Open file sqlite: %v", err)
	}
	defer func() { _ = adapter.Close() }()

	if adapter.Dialect() != storage.DialectSQLite || !adapter.HasCapability(storage.CapWAL) {
		t.Fatalf("expected WAL SQLite adapter, got dialect=%q caps=%#v", adapter.Dialect(), adapter.Capabilities())
	}
}

func TestOpenAllowEnvControlsDatabaseURL(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "from_env.sqlite3")
	t.Setenv("DATABASE_URL", dbPath)

	// AllowEnv false ignores DATABASE_URL and opens in-memory SQLite.
	mem, err := resolver.Open(ctx, resolver.OpenOptions{AllowEnv: false})
	if err != nil {
		t.Fatalf("Open AllowEnv=false: %v", err)
	}
	if mem.HasCapability(storage.CapPersistence) {
		_ = mem.Close()
		t.Fatal("expected AllowEnv=false to ignore DATABASE_URL and stay in-memory")
	}
	_ = mem.Close()

	// AllowEnv true picks up DATABASE_URL.
	persisted, err := resolver.Open(ctx, resolver.OpenOptions{AllowEnv: true})
	if err != nil {
		t.Fatalf("Open AllowEnv=true: %v", err)
	}
	defer func() { _ = persisted.Close() }()
	if !persisted.HasCapability(storage.CapPersistence) {
		t.Fatal("expected AllowEnv=true to open file DB from DATABASE_URL")
	}
}

func TestOpenRoutesPostgresURL(t *testing.T) {
	if pgURL := os.Getenv("POSTGRES_TEST_URL"); pgURL != "" {
		ctx := context.Background()
		t.Setenv("DATABASE_URL", pgURL)

		adapter, err := resolver.Open(ctx, resolver.OpenOptions{AllowEnv: true})
		if err != nil {
			t.Fatalf("Open postgres via DATABASE_URL: %v", err)
		}
		defer func() { _ = adapter.Close() }()

		if adapter.Dialect() != storage.DialectPostgres {
			t.Fatalf("Dialect = %q, want postgres", adapter.Dialect())
		}
		if err := adapter.Ping(ctx); err != nil {
			t.Fatalf("Ping postgres: %v", err)
		}
		return
	}

	// Without POSTGRES_TEST_URL, verify a postgres:// URL routes to PostgreSQL
	// (failing to connect rather than creating a SQLite file).
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	_, err := resolver.Open(ctx, resolver.OpenOptions{
		ConnectionString: "postgresql://invalid:invalid@127.0.0.1:1/nonexistent",
	})
	if err == nil {
		t.Fatal("expected connection error for unreachable postgres:// URL")
	}
}
