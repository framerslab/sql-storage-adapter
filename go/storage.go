// Package storage defines the core, driver-free contracts and SQL utilities for
// sql-storage-adapter-go.
//
// Downstream packages import only the dialect adapter they need (sqlite or
// postgres) while sharing a single Executor, Tx, Conn, and Adapter interface,
// cross-dialect placeholder translation, SQL statement splitting, segment
// helpers, error classification, and retry helpers.
package storage

import (
	"context"
	"database/sql"
	"time"
)

// Dialect identifies the SQL backend spoken by an Executor or Adapter.
type Dialect string

const (
	// DialectSQLite identifies SQLite databases.
	DialectSQLite Dialect = "sqlite"
	// DialectPostgres identifies PostgreSQL databases.
	DialectPostgres Dialect = "postgres"
)

// Capability identifies an optional feature supported by an Adapter.
type Capability string

const (
	CapTransactions  Capability = "transactions"
	CapWAL           Capability = "wal"
	CapLocks         Capability = "locks"
	CapPersistence   Capability = "persistence"
	CapBatch         Capability = "batch"
	CapPrepared      Capability = "prepared"
	CapConcurrent    Capability = "concurrent"
	CapJSON          Capability = "json"
	CapArrays        Capability = "arrays"
	CapAdvisoryLocks Capability = "advisory_locks"
	CapListenNotify  Capability = "listen_notify"
)

// Result holds mutation metadata returned by Exec.
type Result struct {
	RowsAffected    int64
	LastInsertID    int64
	HasLastInsertID bool
}

// ResultFromSQL extracts a Result from a standard database/sql.Result.
// Drivers that do not support LastInsertId (such as PostgreSQL) leave
// HasLastInsertID false.
func ResultFromSQL(res sql.Result) Result {
	if res == nil {
		return Result{}
	}
	var out Result
	if n, err := res.RowsAffected(); err == nil {
		out.RowsAffected = n
	}
	if id, err := res.LastInsertId(); err == nil {
		out.LastInsertID = id
		out.HasLastInsertID = true
	}
	return out
}

// BatchOp describes one statement in a Batch call.
type BatchOp struct {
	Query string
	Args  []any
}

// BatchError records an error from one operation (or -1 for a transaction-level
// failure) during Batch execution.
type BatchError struct {
	Index int
	Err   error
}

// BatchResult summarises the outcome of a Batch execution.
type BatchResult struct {
	Successful int
	Failed     int
	Results    []Result
	Errors     []BatchError
}

// TxOptions controls how a transaction starts.
type TxOptions struct {
	ReadOnly  bool
	Isolation sql.IsolationLevel
}

// WriteTxRetryConfig tunes jittered exponential backoff for retrying transient
// lock or serialization conflicts. Zero or negative fields fall back to
// DefaultWriteTxRetryConfig.
type WriteTxRetryConfig struct {
	InitialBackoff time.Duration
	MaxBackoff     time.Duration
	MaxElapsed     time.Duration
}

// DefaultWriteTxRetryConfig retries transient lock errors with capped jittered
// exponential backoff (250ms -> 500ms -> 1s -> 2s -> 4s -> 5s) up to 90s.
var DefaultWriteTxRetryConfig = WriteTxRetryConfig{
	InitialBackoff: 250 * time.Millisecond,
	MaxBackoff:     5 * time.Second,
	MaxElapsed:     90 * time.Second,
}

// Executor is the common query and mutation surface implemented by Adapter,
// Conn, and Tx.
type Executor interface {
	Dialect() Dialect
	Exec(ctx context.Context, query string, args ...any) (Result, error)
	ExecScript(ctx context.Context, script string) error
	Query(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRow(ctx context.Context, query string, args ...any) *sql.Row
	Batch(ctx context.Context, ops []BatchOp) (BatchResult, error)
}

// Tx represents an open database transaction supporting nested savepoints.
type Tx interface {
	Executor
	Savepoint(ctx context.Context, name string, fn func(tx Tx) error) error
}

// Conn represents a single pinned database connection acquired via
// Adapter.WithConnection. Session-scoped state such as PostgreSQL advisory
// locks stays on this connection for the duration of the callback.
type Conn interface {
	Executor
	Transaction(ctx context.Context, opts *TxOptions, fn func(tx Tx) error) error
	Ping(ctx context.Context) error
}

// Adapter is the top-level SQL storage backend handle.
type Adapter interface {
	Executor
	Kind() string
	Capabilities() map[Capability]bool
	HasCapability(cap Capability) bool
	Transaction(ctx context.Context, opts *TxOptions, fn func(tx Tx) error) error
	WithWriteTx(ctx context.Context, fn func(tx Tx) error) error
	WithConnection(ctx context.Context, fn func(conn Conn) error) error
	Ping(ctx context.Context) error
	DB() *sql.DB
	Close() error
}
