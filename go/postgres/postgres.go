// Package postgres provides the pgx/v5 implementation of storage.Adapter with
// connection pooling, automatic ? -> $n placeholder translation (preserving
// JSONB operators and dollar-quoted strings), schema-based segment isolation,
// pinned connections for session advisory locks, savepoints, and dedicated
// LISTEN/NOTIFY support.
package postgres

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	storage "github.com/framerslab/sql-storage-adapter/go"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
)

// Options configures a PostgreSQL Adapter opened with Open.
type Options struct {
	// ConnectionString is a PostgreSQL DSN or URI (e.g. postgresql://user:pass@host:5432/db).
	ConnectionString string
	// Segment isolates tables in a dedicated PostgreSQL schema, creating it if
	// missing and setting search_path to "<segment>, public" on every connection.
	// Cannot be combined with ExistingDB.
	Segment string
	// MaxConns sets pgxpool maximum connections when positive.
	MaxConns int32
	// MinConns sets pgxpool minimum connections when positive.
	MinConns int32
	// MaxConnLifetime sets pgxpool maximum connection lifetime when positive.
	MaxConnLifetime time.Duration
	// MaxConnIdleTime sets pgxpool maximum idle time when positive.
	MaxConnIdleTime time.Duration
	// ExistingDB wraps a caller-owned *sql.DB instead of creating a new pool.
	// Close() does not close ExistingDB.
	ExistingDB *sql.DB
	// Retry configures optional retry on PostgreSQL serialization/deadlock
	// conflicts (SQLSTATE 40001 / 40P01) in WithWriteTx. When zero-valued,
	// WithWriteTx executes a single write transaction without retrying.
	Retry storage.WriteTxRetryConfig
}

type activeListener struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// Adapter is a PostgreSQL-backed implementation of storage.Adapter.
type Adapter struct {
	db           *sql.DB
	pool         *pgxpool.Pool
	connConfig   *pgx.ConnConfig
	segment      string
	ownsDB       bool
	ownsPool     bool
	retry        storage.WriteTxRetryConfig
	retryEnabled bool
	caps         map[storage.Capability]bool

	mu        sync.Mutex
	closed    bool
	listeners map[uint64]*activeListener
	nextID    uint64
	closeOnce sync.Once
	closeErr  error
}

var (
	_ storage.Adapter = (*Adapter)(nil)
	_ storage.Conn    = (*pgConn)(nil)
	_ storage.Tx      = (*pgTx)(nil)
)

const (
	batchSavepointName = "storage_adapter_batch"
	cleanupTimeout     = 5 * time.Second
)

func hasRetryConfig(cfg storage.WriteTxRetryConfig) bool {
	return cfg.InitialBackoff > 0 || cfg.MaxBackoff > 0 || cfg.MaxElapsed > 0
}

func validateChannel(channel string) error {
	if err := storage.ValidateIdentifier(channel); err != nil {
		return fmt.Errorf("postgres: invalid channel %q: %w", channel, err)
	}
	if len(channel) > storage.MaxSegmentLength {
		return fmt.Errorf("postgres: channel %q exceeds %d bytes", channel, storage.MaxSegmentLength)
	}
	return nil
}

// Open connects to PostgreSQL using pgxpool (or wraps Options.ExistingDB) and
// returns a ready Adapter.
func Open(ctx context.Context, opts Options) (*Adapter, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	retryEnabled := hasRetryConfig(opts.Retry)

	if opts.ExistingDB != nil {
		if opts.Segment != "" {
			return nil, errors.New("postgres: Segment cannot be combined with ExistingDB")
		}
		if err := opts.ExistingDB.PingContext(ctx); err != nil {
			return nil, fmt.Errorf("postgres: ping existing db: %w", err)
		}
		return &Adapter{
			db:           opts.ExistingDB,
			ownsDB:       false,
			ownsPool:     false,
			retry:        opts.Retry,
			retryEnabled: retryEnabled,
			caps:         buildCapabilities(false),
			listeners:    make(map[uint64]*activeListener),
		}, nil
	}

	if opts.ConnectionString == "" {
		return nil, errors.New("postgres: ConnectionString or ExistingDB is required")
	}

	if opts.Segment != "" {
		if _, err := storage.ValidateSegment(opts.Segment); err != nil {
			return nil, fmt.Errorf("postgres: %w", err)
		}
	}

	cfg, err := pgxpool.ParseConfig(opts.ConnectionString)
	if err != nil {
		return nil, fmt.Errorf("postgres: parse connection string: %w", err)
	}
	if opts.MaxConns > 0 {
		cfg.MaxConns = opts.MaxConns
	}
	if opts.MinConns > 0 {
		cfg.MinConns = opts.MinConns
	}
	if opts.MaxConnLifetime > 0 {
		cfg.MaxConnLifetime = opts.MaxConnLifetime
	}
	if opts.MaxConnIdleTime > 0 {
		cfg.MaxConnIdleTime = opts.MaxConnIdleTime
	}
	if opts.Segment != "" {
		if cfg.ConnConfig.RuntimeParams == nil {
			cfg.ConnConfig.RuntimeParams = make(map[string]string)
		}
		cfg.ConnConfig.RuntimeParams["search_path"] = opts.Segment + ", public"
	}

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("postgres: create pool: %w", err)
	}

	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("postgres: ping: %w", err)
	}

	if opts.Segment != "" {
		if _, err := pool.Exec(ctx, "CREATE SCHEMA IF NOT EXISTS "+opts.Segment); err != nil {
			pool.Close()
			return nil, fmt.Errorf("postgres: create segment schema %q: %w", opts.Segment, err)
		}
		var currentSchema string
		if err := pool.QueryRow(ctx, "SELECT COALESCE(current_schema(), '')").Scan(&currentSchema); err != nil {
			pool.Close()
			return nil, fmt.Errorf("postgres: verify segment search_path: %w", err)
		}
		if currentSchema != opts.Segment {
			pool.Close()
			return nil, fmt.Errorf("postgres: expected current_schema %q, got %q", opts.Segment, currentSchema)
		}
	}

	db := stdlib.OpenDBFromPool(pool)

	return &Adapter{
		db:           db,
		pool:         pool,
		connConfig:   cfg.ConnConfig.Copy(),
		segment:      opts.Segment,
		ownsDB:       true,
		ownsPool:     true,
		retry:        opts.Retry,
		retryEnabled: retryEnabled,
		caps:         buildCapabilities(true),
		listeners:    make(map[uint64]*activeListener),
	}, nil
}

func buildCapabilities(hasConnConfig bool) map[storage.Capability]bool {
	return map[storage.Capability]bool{
		storage.CapTransactions:  true,
		storage.CapPersistence:   true,
		storage.CapBatch:         true,
		storage.CapPrepared:      true,
		storage.CapConcurrent:    true,
		storage.CapJSON:          true,
		storage.CapArrays:        true,
		storage.CapAdvisoryLocks: true,
		storage.CapListenNotify:  hasConnConfig,
	}
}

// Dialect returns storage.DialectPostgres.
func (a *Adapter) Dialect() storage.Dialect { return storage.DialectPostgres }

// Kind returns "postgres".
func (a *Adapter) Kind() string { return "postgres" }

// Segment returns the configured PostgreSQL schema segment, or "".
func (a *Adapter) Segment() string { return a.segment }

// Capabilities returns a copy of the adapter's capability map.
func (a *Adapter) Capabilities() map[storage.Capability]bool {
	out := make(map[storage.Capability]bool, len(a.caps))
	for k, v := range a.caps {
		out[k] = v
	}
	return out
}

// HasCapability reports whether the adapter supports cap.
func (a *Adapter) HasCapability(cap storage.Capability) bool {
	return a.caps[cap]
}

// DB returns the underlying *sql.DB handle.
func (a *Adapter) DB() *sql.DB { return a.db }

// Pool returns the underlying *pgxpool.Pool, or nil when opened via ExistingDB.
func (a *Adapter) Pool() *pgxpool.Pool { return a.pool }

// Ping verifies database connectivity.
func (a *Adapter) Ping(ctx context.Context) error {
	if a == nil || a.db == nil {
		return errors.New("postgres: adapter is closed")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return a.db.PingContext(ctx)
}

// Close stops active LISTEN connections and closes any owned *sql.DB and
// *pgxpool.Pool handles. Repeated calls are safe and idempotent.
func (a *Adapter) Close() error {
	if a == nil {
		return nil
	}
	a.closeOnce.Do(func() {
		a.mu.Lock()
		a.closed = true
		active := make([]*activeListener, 0, len(a.listeners))
		for _, l := range a.listeners {
			active = append(active, l)
		}
		a.mu.Unlock()

		for _, l := range active {
			l.cancel()
		}
		for _, l := range active {
			<-l.done
		}

		if a.ownsDB && a.db != nil {
			a.closeErr = a.db.Close()
		}
		if a.ownsPool && a.pool != nil {
			a.pool.Close()
		}
	})
	return a.closeErr
}

// Exec executes a SQL statement, translating ? placeholders to $n.
func (a *Adapter) Exec(ctx context.Context, query string, args ...any) (storage.Result, error) {
	if a == nil || a.db == nil {
		return storage.Result{}, errors.New("postgres: adapter is closed")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	q := storage.ToPostgresSQL(query, len(args))
	raw, err := a.db.ExecContext(ctx, q, args...)
	if err != nil {
		return storage.Result{}, err
	}
	return storage.ResultFromSQL(raw), nil
}

// ExecScript splits script using PostgreSQL lexical rules and executes each
// statement in order.
func (a *Adapter) ExecScript(ctx context.Context, script string) error {
	if a == nil || a.db == nil {
		return errors.New("postgres: adapter is closed")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	for _, stmt := range storage.SplitSQLStatements(script, storage.DialectPostgres) {
		if _, err := a.db.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	return nil
}

// Query executes a query returning rows, translating ? placeholders to $n.
func (a *Adapter) Query(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if a == nil || a.db == nil {
		return nil, errors.New("postgres: adapter is closed")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	q := storage.ToPostgresSQL(query, len(args))
	return a.db.QueryContext(ctx, q, args...)
}

// QueryRow executes a query returning at most one row, translating ? placeholders to $n.
func (a *Adapter) QueryRow(ctx context.Context, query string, args ...any) *sql.Row {
	if ctx == nil {
		ctx = context.Background()
	}
	q := storage.ToPostgresSQL(query, len(args))
	return a.db.QueryRowContext(ctx, q, args...)
}

// Batch executes ops inside a single write transaction, isolating each
// operation with a savepoint so individual statement failures do not abort the
// transaction.
func (a *Adapter) Batch(ctx context.Context, ops []storage.BatchOp) (storage.BatchResult, error) {
	if a == nil || a.db == nil {
		err := errors.New("postgres: adapter is closed")
		return failedBatch(len(ops), err), err
	}
	if len(ops) == 0 {
		return storage.BatchResult{}, nil
	}
	var result storage.BatchResult
	err := a.WithWriteTx(ctx, func(tx storage.Tx) error {
		var batchErr error
		result, batchErr = tx.Batch(ctx, ops)
		return batchErr
	})
	if err != nil {
		return failedBatch(len(ops), err), err
	}
	return result, nil
}

// Transaction executes fn inside a PostgreSQL transaction configured by opts,
// rolling back on error or panic.
func (a *Adapter) Transaction(ctx context.Context, opts *storage.TxOptions, fn func(tx storage.Tx) error) error {
	if a == nil || a.db == nil {
		return errors.New("postgres: adapter is closed")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var sqlOpts *sql.TxOptions
	if opts != nil {
		sqlOpts = &sql.TxOptions{
			ReadOnly:  opts.ReadOnly,
			Isolation: opts.Isolation,
		}
	}
	tx, err := a.db.BeginTx(ctx, sqlOpts)
	if err != nil {
		return fmt.Errorf("postgres: begin tx: %w", err)
	}
	return runTx(tx, fn)
}

// WithWriteTx executes fn inside a write transaction. When Options.Retry is
// configured with positive durations, serialization and deadlock errors
// (SQLSTATE 40001 / 40P01) are retried with jittered backoff.
func (a *Adapter) WithWriteTx(ctx context.Context, fn func(tx storage.Tx) error) error {
	if a == nil || a.db == nil {
		return errors.New("postgres: adapter is closed")
	}
	if !a.retryEnabled {
		return a.Transaction(ctx, nil, fn)
	}
	return a.WithWriteTxConfig(ctx, a.retry, fn)
}

// WithWriteTxConfig executes fn inside a write transaction, retrying
// PostgreSQL serialization and deadlock conflicts (SQLSTATE 40001 / 40P01)
// according to cfg.
func (a *Adapter) WithWriteTxConfig(ctx context.Context, cfg storage.WriteTxRetryConfig, fn func(tx storage.Tx) error) error {
	if a == nil || a.db == nil {
		return errors.New("postgres: adapter is closed")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return storage.WithRetry(ctx, cfg, storage.IsSerializationFailure, func() error {
		return a.Transaction(ctx, nil, fn)
	})
}

// WithConnection pins a single *sql.Conn from the pool for the duration of fn.
// Session-scoped PostgreSQL state (such as pg_advisory_lock / pg_advisory_unlock
// or outside-transaction DDL like CREATE INDEX CONCURRENTLY) stays on this
// connection.
func (a *Adapter) WithConnection(ctx context.Context, fn func(conn storage.Conn) error) error {
	if a == nil || a.db == nil {
		return errors.New("postgres: adapter is closed")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	conn, err := a.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	return fn(&pgConn{conn: conn})
}

// Notify sends a PostgreSQL NOTIFY event via pg_notify($1, $2) on channel.
func (a *Adapter) Notify(ctx context.Context, channel, payload string) error {
	if a == nil || a.db == nil {
		return errors.New("postgres: adapter is closed")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateChannel(channel); err != nil {
		return err
	}
	_, err := a.db.ExecContext(ctx, "SELECT pg_notify($1, $2)", channel, payload)
	return err
}

// Listen opens a dedicated pgx.Conn, executes LISTEN on channel synchronously
// so notifications sent after Listen returns are not missed, and dispatches
// each notification payload to handler in a background goroutine.
//
// Listening stops cleanly when stop() is called, when ctx is canceled, or when
// Adapter.Close() is called.
func (a *Adapter) Listen(ctx context.Context, channel string, handler func(payload string)) (func() error, error) {
	if a == nil || a.db == nil {
		return nil, errors.New("postgres: adapter is closed")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := validateChannel(channel); err != nil {
		return nil, err
	}
	if handler == nil {
		return nil, errors.New("postgres: Listen handler must not be nil")
	}
	if a.connConfig == nil {
		return nil, errors.New("postgres: Listen requires an adapter opened with ConnectionString")
	}

	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return nil, errors.New("postgres: adapter is closed")
	}
	a.mu.Unlock()

	conn, err := pgx.ConnectConfig(ctx, a.connConfig.Copy())
	if err != nil {
		return nil, fmt.Errorf("postgres: listen connect: %w", err)
	}
	if _, err := conn.Exec(ctx, `LISTEN "`+channel+`"`); err != nil {
		closeCtx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
		_ = conn.Close(closeCtx)
		cancel()
		return nil, fmt.Errorf("postgres: listen %s: %w", channel, err)
	}

	listenCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	entry := &activeListener{cancel: cancel, done: done}

	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		cancel()
		closeCtx, cCancel := context.WithTimeout(context.Background(), cleanupTimeout)
		_ = conn.Close(closeCtx)
		cCancel()
		close(done)
		return nil, errors.New("postgres: adapter is closed")
	}
	a.nextID++
	id := a.nextID
	a.listeners[id] = entry
	a.mu.Unlock()

	go func() {
		defer func() {
			a.mu.Lock()
			delete(a.listeners, id)
			a.mu.Unlock()

			closeCtx, cCancel := context.WithTimeout(context.Background(), cleanupTimeout)
			_, _ = conn.Exec(closeCtx, `UNLISTEN "`+channel+`"`)
			_ = conn.Close(closeCtx)
			cCancel()
			close(done)
		}()

		for {
			notification, waitErr := conn.WaitForNotification(listenCtx)
			if waitErr != nil {
				return
			}
			if notification != nil {
				handler(notification.Payload)
			}
		}
	}()

	var stopOnce sync.Once
	stop := func() error {
		stopOnce.Do(func() {
			cancel()
			<-done
		})
		return nil
	}
	return stop, nil
}

func runTx(tx *sql.Tx, fn func(tx storage.Tx) error) error {
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	if err := fn(&pgTx{tx: tx}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("postgres: commit tx: %w", err)
	}
	committed = true
	return nil
}

type pgConn struct {
	conn *sql.Conn
}

func (c *pgConn) Dialect() storage.Dialect { return storage.DialectPostgres }

func (c *pgConn) Ping(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	return c.conn.PingContext(ctx)
}

func (c *pgConn) Exec(ctx context.Context, query string, args ...any) (storage.Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	q := storage.ToPostgresSQL(query, len(args))
	raw, err := c.conn.ExecContext(ctx, q, args...)
	if err != nil {
		return storage.Result{}, err
	}
	return storage.ResultFromSQL(raw), nil
}

func (c *pgConn) ExecScript(ctx context.Context, script string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	for _, stmt := range storage.SplitSQLStatements(script, storage.DialectPostgres) {
		if _, err := c.conn.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	return nil
}

func (c *pgConn) Query(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	q := storage.ToPostgresSQL(query, len(args))
	return c.conn.QueryContext(ctx, q, args...)
}

func (c *pgConn) QueryRow(ctx context.Context, query string, args ...any) *sql.Row {
	if ctx == nil {
		ctx = context.Background()
	}
	q := storage.ToPostgresSQL(query, len(args))
	return c.conn.QueryRowContext(ctx, q, args...)
}

func (c *pgConn) Batch(ctx context.Context, ops []storage.BatchOp) (storage.BatchResult, error) {
	if len(ops) == 0 {
		return storage.BatchResult{}, nil
	}
	var result storage.BatchResult
	err := c.Transaction(ctx, nil, func(tx storage.Tx) error {
		var batchErr error
		result, batchErr = tx.Batch(ctx, ops)
		return batchErr
	})
	if err != nil {
		return failedBatch(len(ops), err), err
	}
	return result, nil
}

func (c *pgConn) Transaction(ctx context.Context, opts *storage.TxOptions, fn func(tx storage.Tx) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	var sqlOpts *sql.TxOptions
	if opts != nil {
		sqlOpts = &sql.TxOptions{
			ReadOnly:  opts.ReadOnly,
			Isolation: opts.Isolation,
		}
	}
	tx, err := c.conn.BeginTx(ctx, sqlOpts)
	if err != nil {
		return fmt.Errorf("postgres: begin tx on connection: %w", err)
	}
	return runTx(tx, fn)
}

type pgTx struct {
	tx *sql.Tx
}

func (t *pgTx) Dialect() storage.Dialect { return storage.DialectPostgres }

func (t *pgTx) Exec(ctx context.Context, query string, args ...any) (storage.Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	q := storage.ToPostgresSQL(query, len(args))
	raw, err := t.tx.ExecContext(ctx, q, args...)
	if err != nil {
		return storage.Result{}, err
	}
	return storage.ResultFromSQL(raw), nil
}

func (t *pgTx) ExecScript(ctx context.Context, script string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	for _, stmt := range storage.SplitSQLStatements(script, storage.DialectPostgres) {
		if _, err := t.tx.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	return nil
}

func (t *pgTx) Query(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	q := storage.ToPostgresSQL(query, len(args))
	return t.tx.QueryContext(ctx, q, args...)
}

func (t *pgTx) QueryRow(ctx context.Context, query string, args ...any) *sql.Row {
	if ctx == nil {
		ctx = context.Background()
	}
	q := storage.ToPostgresSQL(query, len(args))
	return t.tx.QueryRowContext(ctx, q, args...)
}

func (t *pgTx) Savepoint(ctx context.Context, name string, fn func(tx storage.Tx) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := storage.ValidateIdentifier(name); err != nil {
		return fmt.Errorf("postgres: savepoint name: %w", err)
	}
	if _, err := t.tx.ExecContext(ctx, "SAVEPOINT "+name); err != nil {
		return fmt.Errorf("postgres: savepoint %s: %w", name, err)
	}
	released := false
	defer func() {
		if !released {
			rbCtx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
			_, _ = t.tx.ExecContext(rbCtx, "ROLLBACK TO SAVEPOINT "+name)
			_, _ = t.tx.ExecContext(rbCtx, "RELEASE SAVEPOINT "+name)
			cancel()
		}
	}()
	if err := fn(t); err != nil {
		return err
	}
	if _, err := t.tx.ExecContext(ctx, "RELEASE SAVEPOINT "+name); err != nil {
		return fmt.Errorf("postgres: release savepoint %s: %w", name, err)
	}
	released = true
	return nil
}

func (t *pgTx) Batch(ctx context.Context, ops []storage.BatchOp) (storage.BatchResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	res := storage.BatchResult{
		Results: make([]storage.Result, 0, len(ops)),
	}
	for i, op := range ops {
		q := storage.ToPostgresSQL(op.Query, len(op.Args))
		var opErr error
		var raw sql.Result
		spName := batchSavepointName + "_" + strconv.Itoa(i)
		spErr := t.Savepoint(ctx, spName, func(_ storage.Tx) error {
			var execErr error
			raw, execErr = t.tx.ExecContext(ctx, q, op.Args...)
			if execErr != nil {
				opErr = execErr
				return execErr
			}
			return nil
		})
		if spErr != nil {
			if opErr == nil || ctx.Err() != nil || storage.IsSerializationFailure(spErr) {
				return res, spErr
			}
			res.Failed++
			res.Errors = append(res.Errors, storage.BatchError{Index: i, Err: opErr})
			continue
		}
		res.Successful++
		res.Results = append(res.Results, storage.ResultFromSQL(raw))
	}
	return res, nil
}

func failedBatch(count int, err error) storage.BatchResult {
	return storage.BatchResult{
		Successful: 0,
		Failed:     count,
		Errors:     []storage.BatchError{{Index: -1, Err: err}},
	}
}
