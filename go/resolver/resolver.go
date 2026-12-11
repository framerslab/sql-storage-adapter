// Package resolver opens a PostgreSQL or SQLite storage.Adapter based on
// connection options and optional DATABASE_URL inspection.
package resolver

import (
	"context"
	"os"
	"strings"
	"time"

	storage "github.com/framerslab/sql-storage-adapter/go"
	"github.com/framerslab/sql-storage-adapter/go/postgres"
	"github.com/framerslab/sql-storage-adapter/go/sqlite"
)

// OpenOptions configures adapter selection and backend parameters.
type OpenOptions struct {
	// ConnectionString selects PostgreSQL when it begins with "postgres://" or
	// "postgresql://". Otherwise, when FilePath is empty, it is passed to SQLite.
	ConnectionString string
	// AllowEnv falls back to the DATABASE_URL environment variable when
	// ConnectionString is empty.
	AllowEnv bool
	// FilePath sets the SQLite database file path (or ":memory:" when empty).
	FilePath string
	// Segment isolates tables in a PostgreSQL schema or a sibling SQLite file.
	Segment string
	// ReadOnly opens a SQLite database in read-only mode.
	ReadOnly bool
	// ForeignKeys explicitly toggles SQLite PRAGMA foreign_keys when non-nil.
	ForeignKeys *bool
	// BusyTimeout sets SQLite PRAGMA busy_timeout.
	BusyTimeout time.Duration
	// MaxConns sets pgxpool maximum connections for PostgreSQL.
	MaxConns int32
	// MinConns sets pgxpool minimum connections for PostgreSQL.
	MinConns int32
	// MaxConnLifetime sets pgxpool maximum connection lifetime for PostgreSQL.
	MaxConnLifetime time.Duration
	// MaxConnIdleTime sets pgxpool maximum idle time for PostgreSQL.
	MaxConnIdleTime time.Duration
	// Retry configures write transaction retry backoff.
	Retry storage.WriteTxRetryConfig
}

func isPostgresURL(dsn string) bool {
	lower := strings.ToLower(strings.TrimSpace(dsn))
	return strings.HasPrefix(lower, "postgres://") || strings.HasPrefix(lower, "postgresql://")
}

// Open resolves and opens either a PostgreSQL or SQLite storage.Adapter.
//
// PostgreSQL is selected when ConnectionString (or DATABASE_URL when AllowEnv
// is true) starts with "postgres://" or "postgresql://". Otherwise SQLite is
// opened using FilePath (or ConnectionString if FilePath is empty, defaulting
// to ":memory:").
func Open(ctx context.Context, opts OpenOptions) (storage.Adapter, error) {
	connStr := strings.TrimSpace(opts.ConnectionString)
	if connStr == "" && opts.AllowEnv {
		connStr = strings.TrimSpace(os.Getenv("DATABASE_URL"))
	}

	if isPostgresURL(connStr) {
		return postgres.Open(ctx, postgres.Options{
			ConnectionString: connStr,
			Segment:          opts.Segment,
			MaxConns:         opts.MaxConns,
			MinConns:         opts.MinConns,
			MaxConnLifetime:  opts.MaxConnLifetime,
			MaxConnIdleTime:  opts.MaxConnIdleTime,
			Retry:            opts.Retry,
		})
	}

	filePath := opts.FilePath
	if filePath == "" && connStr != "" {
		filePath = connStr
	}

	return sqlite.Open(ctx, sqlite.Options{
		FilePath:    filePath,
		Segment:     opts.Segment,
		ReadOnly:    opts.ReadOnly,
		ForeignKeys: opts.ForeignKeys,
		BusyTimeout: opts.BusyTimeout,
		Retry:       opts.Retry,
	})
}
