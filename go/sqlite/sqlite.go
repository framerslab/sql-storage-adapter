// Package sqlite provides the pure-Go modernc.org/sqlite implementation of
// storage.Adapter with WAL defaults, BEGIN IMMEDIATE write transactions,
// jittered SQLITE_BUSY/SQLITE_LOCKED retries, savepoints, and $n -> ?
// placeholder translation.
package sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	storage "github.com/framerslab/sql-storage-adapter/go"
	_ "modernc.org/sqlite"
)

// Options configures a SQLite Adapter opened with Open.
type Options struct {
	// FilePath is the database path, a file: URI, or ":memory:" (default when empty).
	FilePath string
	// Segment isolates this adapter in a sibling database file (<name>-<segment><ext>).
	// In-memory paths are kept as-is after validating Segment.
	Segment string
	// ReadOnly opens the database read-only (mode=ro on file DBs and PRAGMA query_only=ON).
	ReadOnly bool
	// BusyTimeout sets SQLite's PRAGMA busy_timeout. Default: 5s.
	BusyTimeout time.Duration
	// JournalMode sets PRAGMA journal_mode on writable file DBs. Default: "WAL".
	JournalMode string
	// JournalSizeLimit sets PRAGMA journal_size_limit on writable file DBs.
	// Default: 64 MiB (67108864) when 0. Set negative to leave SQLite's default.
	JournalSizeLimit int64
	// Synchronous sets PRAGMA synchronous on writable DBs. Default: "NORMAL".
	Synchronous string
	// ForeignKeys explicitly sets PRAGMA foreign_keys ON or OFF when non-nil.
	ForeignKeys *bool
	// MaxOpenConns sets sql.DB MaxOpenConns and MaxIdleConns. Default: 1.
	// Private in-memory databases without cache=shared always clamp to 1 so
	// pooled operations share the same database instance.
	MaxOpenConns int
	// Retry configures jittered backoff for transient SQLITE_BUSY/SQLITE_LOCKED errors.
	Retry storage.WriteTxRetryConfig
}

// Adapter is a SQLite-backed implementation of storage.Adapter.
type Adapter struct {
	db       *sql.DB
	path     string
	inMemory bool
	readOnly bool
	retry    storage.WriteTxRetryConfig
	caps     map[storage.Capability]bool
}

var (
	_ storage.Adapter = (*Adapter)(nil)
	_ storage.Conn    = (*sqliteConn)(nil)
	_ storage.Tx      = (*sqliteTx)(nil)
)

const (
	defaultBusyTimeout      = 5 * time.Second
	defaultJournalSizeLimit = int64(64 * 1024 * 1024)
	batchSavepointName      = "storage_adapter_batch"
	cleanupTimeout          = 5 * time.Second
)

var allowedJournalModes = map[string]string{
	"delete":   "DELETE",
	"truncate": "TRUNCATE",
	"persist":  "PERSIST",
	"memory":   "MEMORY",
	"wal":      "WAL",
	"off":      "OFF",
}

var allowedSynchronousModes = map[string]string{
	"off":    "OFF",
	"normal": "NORMAL",
	"full":   "FULL",
	"extra":  "EXTRA",
	"0":      "0",
	"1":      "1",
	"2":      "2",
	"3":      "3",
}

// errValuer surfaces a pre-execution error (such as mixed placeholders) through
// database/sql's *sql.Row, whose Scan/Err methods return the wrapped error.
type errValuer struct{ err error }

func (e errValuer) Value() (driver.Value, error) { return nil, e.err }

// savepointCleanupError indicates that rolling back or releasing a savepoint
// failed (for example, when an ON CONFLICT ROLLBACK statement aborted the
// surrounding transaction).
type savepointCleanupError struct {
	opErr      error
	cleanupErr error
}

func (e *savepointCleanupError) Error() string {
	return fmt.Sprintf("sqlite: savepoint cleanup failed after %v: %v", e.opErr, e.cleanupErr)
}

func (e *savepointCleanupError) Unwrap() []error {
	return []error{e.opErr, e.cleanupErr}
}

// Open opens and initializes a SQLite database using modernc.org/sqlite.
func Open(ctx context.Context, opts Options) (*Adapter, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	rawPath := opts.FilePath
	if rawPath == "" {
		rawPath = ":memory:"
	}

	resolvedPath := rawPath
	if opts.Segment != "" {
		var err error
		resolvedPath, err = storage.SegmentFilePath(rawPath, opts.Segment)
		if err != nil {
			return nil, fmt.Errorf("sqlite: %w", err)
		}
	}

	inMem := storage.NamesInMemoryDatabase(resolvedPath) || strings.Contains(resolvedPath, "mode=memory")

	busyTimeout := opts.BusyTimeout
	if busyTimeout <= 0 {
		busyTimeout = defaultBusyTimeout
	}
	busyMs := busyTimeout.Milliseconds()
	if busyMs <= 0 {
		busyMs = 1
	}

	journalMode := ""
	if opts.JournalMode != "" {
		canonical, ok := allowedJournalModes[strings.ToLower(strings.TrimSpace(opts.JournalMode))]
		if !ok {
			return nil, fmt.Errorf("sqlite: unsupported journal_mode %q", opts.JournalMode)
		}
		journalMode = canonical
	} else if !inMem && !opts.ReadOnly {
		journalMode = "WAL"
	}

	journalSizeLimit := opts.JournalSizeLimit
	if journalSizeLimit == 0 && !inMem && !opts.ReadOnly {
		journalSizeLimit = defaultJournalSizeLimit
	}

	synchronous := ""
	if opts.Synchronous != "" {
		canonical, ok := allowedSynchronousModes[strings.ToLower(strings.TrimSpace(opts.Synchronous))]
		if !ok {
			return nil, fmt.Errorf("sqlite: unsupported synchronous mode %q", opts.Synchronous)
		}
		synchronous = canonical
	} else if !opts.ReadOnly {
		synchronous = "NORMAL"
	}

	maxOpen := opts.MaxOpenConns
	if maxOpen <= 0 || (inMem && !strings.Contains(resolvedPath, "cache=shared")) {
		maxOpen = 1
	}

	dsn, err := buildDSN(resolvedPath, inMem, opts.ReadOnly, busyMs, journalMode, journalSizeLimit, synchronous, opts.ForeignKeys)
	if err != nil {
		return nil, err
	}

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("sqlite: open: %w", err)
	}
	db.SetMaxOpenConns(maxOpen)
	db.SetMaxIdleConns(maxOpen)

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("sqlite: ping: %w", err)
	}

	retryCfg := opts.Retry
	if !inMem && !opts.ReadOnly && journalMode == "WAL" {
		var actualMode string
		err := storage.WithRetry(ctx, retryCfg, storage.IsBusyOrLocked, func() error {
			return db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&actualMode)
		})
		if err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("sqlite: verify WAL journal_mode: %w", err)
		}
		if !strings.EqualFold(actualMode, "wal") {
			_ = db.Close()
			return nil, fmt.Errorf("sqlite: expected WAL journal_mode, got %q", actualMode)
		}
	}

	caps := map[storage.Capability]bool{
		storage.CapTransactions: true,
		storage.CapWAL:          !inMem && !opts.ReadOnly && strings.EqualFold(journalMode, "WAL"),
		storage.CapLocks:        !inMem,
		storage.CapPersistence:  !inMem,
		storage.CapBatch:        true,
		storage.CapPrepared:     true,
		storage.CapJSON:         true,
	}

	return &Adapter{
		db:       db,
		path:     resolvedPath,
		inMemory: inMem,
		readOnly: opts.ReadOnly,
		retry:    retryCfg,
		caps:     caps,
	}, nil
}

func buildDSN(
	resolvedPath string,
	inMem bool,
	readOnly bool,
	busyMs int64,
	journalMode string,
	journalSizeLimit int64,
	synchronous string,
	foreignKeys *bool,
) (string, error) {
	q := url.Values{}
	baseURI := ""

	switch {
	case resolvedPath == ":memory:":
		baseURI = "file::memory:"
	case strings.HasPrefix(resolvedPath, "file:"):
		if idx := strings.IndexByte(resolvedPath, '?'); idx >= 0 {
			baseURI = resolvedPath[:idx]
			existing, err := url.ParseQuery(resolvedPath[idx+1:])
			if err != nil {
				return "", fmt.Errorf("sqlite: parse URI query: %w", err)
			}
			q = existing
		} else {
			baseURI = resolvedPath
		}
	default:
		abs, err := filepath.Abs(resolvedPath)
		if err != nil {
			return "", fmt.Errorf("sqlite: resolve path: %w", err)
		}
		u := url.URL{Scheme: "file", Path: sqliteURIPath(filepath.ToSlash(abs))}
		baseURI = u.String()
	}

	// Apply busy_timeout first so subsequent initialization pragmas (such as
	// journal_mode=WAL) wait cleanly if another connection briefly holds a lock.
	leadingPragmas := []string{fmt.Sprintf("busy_timeout(%d)", busyMs)}
	var trailingPragmas []string
	if readOnly {
		if !inMem {
			// Force mode=ro even if the input file: URI carried mode=rw/rwc.
			q.Set("mode", "ro")
		}
		// Apply query_only(ON) after any URI-supplied pragmas so a URI cannot
		// disable read-only enforcement.
		trailingPragmas = append(trailingPragmas, "query_only(ON)")
	} else {
		if !inMem && journalMode != "" {
			leadingPragmas = append(leadingPragmas, fmt.Sprintf("journal_mode(%s)", journalMode))
		}
		if !inMem && journalSizeLimit > 0 {
			leadingPragmas = append(leadingPragmas, fmt.Sprintf("journal_size_limit(%d)", journalSizeLimit))
		}
		if synchronous != "" {
			leadingPragmas = append(leadingPragmas, fmt.Sprintf("synchronous(%s)", synchronous))
		}
		if q.Get("_txlock") == "" {
			q.Set("_txlock", "immediate")
		}
	}
	if foreignKeys != nil {
		if *foreignKeys {
			trailingPragmas = append(trailingPragmas, "foreign_keys(ON)")
		} else {
			trailingPragmas = append(trailingPragmas, "foreign_keys(OFF)")
		}
	}

	existingPragmas := q["_pragma"]
	combinedPragmas := make([]string, 0, len(leadingPragmas)+len(existingPragmas)+len(trailingPragmas))
	combinedPragmas = append(combinedPragmas, leadingPragmas...)
	combinedPragmas = append(combinedPragmas, existingPragmas...)
	combinedPragmas = append(combinedPragmas, trailingPragmas...)
	q["_pragma"] = combinedPragmas

	return baseURI + "?" + q.Encode(), nil
}

func sqliteURIPath(path string) string {
	if len(path) >= 2 && path[1] == ':' &&
		((path[0] >= 'A' && path[0] <= 'Z') || (path[0] >= 'a' && path[0] <= 'z')) {
		return "/" + path
	}
	return path
}

// leadingSQLKeyword returns the first uppercase SQL keyword in stmt past
// leading whitespace and comments, or "" if none is present.
func leadingSQLKeyword(stmt string) string {
	n := len(stmt)
	i := 0
	for i < n {
		c := stmt[i]
		if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == ';' {
			i++
			continue
		}
		if c == '-' && i+1 < n && stmt[i+1] == '-' {
			if nl := strings.IndexByte(stmt[i+2:], '\n'); nl >= 0 {
				i = i + 2 + nl + 1
				continue
			}
			return ""
		}
		if c == '/' && i+1 < n && stmt[i+1] == '*' {
			if end := strings.Index(stmt[i+2:], "*/"); end >= 0 {
				i = i + 2 + end + 2
				continue
			}
			return ""
		}
		break
	}
	start := i
	for i < n && ((stmt[i] >= 'A' && stmt[i] <= 'Z') || (stmt[i] >= 'a' && stmt[i] <= 'z')) {
		i++
	}
	return strings.ToUpper(stmt[start:i])
}

func scriptHasExplicitTxControl(stmts []string) bool {
	for _, stmt := range stmts {
		switch leadingSQLKeyword(stmt) {
		case "BEGIN", "COMMIT", "END", "ROLLBACK", "SAVEPOINT", "RELEASE":
			return true
		}
	}
	return false
}

type sqlExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func execSQLiteScript(ctx context.Context, execer sqlExecer, retry storage.WriteTxRetryConfig, script string) error {
	if strings.TrimSpace(script) == "" {
		return nil
	}
	stmts := storage.SplitSQLStatements(script, storage.DialectSQLite)
	if len(stmts) == 0 {
		return nil
	}
	// Scripts that manage their own transaction boundaries run verbatim once so
	// retries never replay partial transaction state.
	if scriptHasExplicitTxControl(stmts) {
		_, err := execer.ExecContext(ctx, script)
		return err
	}
	// Run statements individually with per-statement busy retries so contention
	// on statement N never replays statements 0..N-1.
	for _, stmt := range stmts {
		if err := storage.WithRetry(ctx, retry, storage.IsBusyOrLocked, func() error {
			_, err := execer.ExecContext(ctx, stmt)
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}

// Path returns the resolved database path (including any segment suffix).
func (a *Adapter) Path() string { return a.path }

// Dialect returns storage.DialectSQLite.
func (a *Adapter) Dialect() storage.Dialect { return storage.DialectSQLite }

// Kind returns "sqlite".
func (a *Adapter) Kind() string { return "sqlite" }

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

// Ping verifies that the database connection is alive.
func (a *Adapter) Ping(ctx context.Context) error {
	if a == nil || a.db == nil {
		return errors.New("sqlite: adapter is closed")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return a.db.PingContext(ctx)
}

// Close closes the underlying *sql.DB handle.
func (a *Adapter) Close() error {
	if a == nil || a.db == nil {
		return nil
	}
	return a.db.Close()
}

// Exec executes a SQL statement outside an explicit transaction, translating
// $n placeholders and retrying transient SQLITE_BUSY/SQLITE_LOCKED errors.
func (a *Adapter) Exec(ctx context.Context, query string, args ...any) (storage.Result, error) {
	if a == nil || a.db == nil {
		return storage.Result{}, errors.New("sqlite: adapter is closed")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	q, rewrittenArgs, err := storage.ToSQLiteSQL(query, args)
	if err != nil {
		return storage.Result{}, err
	}
	var raw sql.Result
	err = storage.WithRetry(ctx, a.retry, storage.IsBusyOrLocked, func() error {
		var execErr error
		raw, execErr = a.db.ExecContext(ctx, q, rewrittenArgs...)
		return execErr
	})
	if err != nil {
		return storage.Result{}, err
	}
	return storage.ResultFromSQL(raw), nil
}

// ExecScript executes a multi-statement SQL script, retrying transient
// SQLITE_BUSY/SQLITE_LOCKED errors per statement without replaying earlier
// statements that already committed.
func (a *Adapter) ExecScript(ctx context.Context, script string) error {
	if a == nil || a.db == nil {
		return errors.New("sqlite: adapter is closed")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return execSQLiteScript(ctx, a.db, a.retry, script)
}

// Query executes a query returning rows, translating $n placeholders and
// retrying transient SQLITE_BUSY/SQLITE_LOCKED errors while acquiring rows.
func (a *Adapter) Query(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if a == nil || a.db == nil {
		return nil, errors.New("sqlite: adapter is closed")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	q, rewrittenArgs, err := storage.ToSQLiteSQL(query, args)
	if err != nil {
		return nil, err
	}
	var rows *sql.Rows
	err = storage.WithRetry(ctx, a.retry, storage.IsBusyOrLocked, func() error {
		var qErr error
		rows, qErr = a.db.QueryContext(ctx, q, rewrittenArgs...)
		return qErr
	})
	if err != nil {
		return nil, err
	}
	return rows, nil
}

// QueryRow executes a query expected to return at most one row, translating $n
// placeholders. Any placeholder translation error is surfaced through Row.Scan / Row.Err.
func (a *Adapter) QueryRow(ctx context.Context, query string, args ...any) *sql.Row {
	if ctx == nil {
		ctx = context.Background()
	}
	q, rewrittenArgs, err := storage.ToSQLiteSQL(query, args)
	if err != nil {
		return a.db.QueryRowContext(ctx, "SELECT ?", errValuer{err: err})
	}
	return a.db.QueryRowContext(ctx, q, rewrittenArgs...)
}

// Batch executes ops inside a single write transaction, isolating each
// operation with a savepoint so individual statement failures do not abort the
// remaining operations. If the transaction itself fails (or busy retries are
// exhausted), nothing commits and an error is returned with Index -1.
func (a *Adapter) Batch(ctx context.Context, ops []storage.BatchOp) (storage.BatchResult, error) {
	if a == nil || a.db == nil {
		err := errors.New("sqlite: adapter is closed")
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

// Transaction executes fn inside a SQLite transaction.
//
// Write transactions (opts == nil || !opts.ReadOnly) pin a connection, execute
// BEGIN IMMEDIATE, commit or roll back (including on panic), and retry
// transient SQLITE_BUSY/SQLITE_LOCKED errors across BEGIN IMMEDIATE, fn, and
// COMMIT.
//
// Read-only transactions (opts != nil && opts.ReadOnly) pin a connection,
// enable PRAGMA query_only = ON (restoring its prior value afterward), execute
// BEGIN DEFERRED, and always conclude with ROLLBACK so no write can ever commit.
func (a *Adapter) Transaction(ctx context.Context, opts *storage.TxOptions, fn func(tx storage.Tx) error) error {
	if a == nil || a.db == nil {
		return errors.New("sqlite: adapter is closed")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if opts != nil && opts.ReadOnly {
		conn, err := a.db.Conn(ctx)
		if err != nil {
			return err
		}
		defer func() { _ = conn.Close() }()
		return runReadOnlyTxOnConn(ctx, conn, a.readOnly, fn)
	}
	return a.WithWriteTxConfig(ctx, a.retry, fn)
}

// WithWriteTx executes fn inside a BEGIN IMMEDIATE write transaction using the
// adapter's retry configuration.
func (a *Adapter) WithWriteTx(ctx context.Context, fn func(tx storage.Tx) error) error {
	return a.WithWriteTxConfig(ctx, a.retry, fn)
}

// WithWriteTxConfig executes fn inside a BEGIN IMMEDIATE write transaction,
// retrying transient SQLITE_BUSY/SQLITE_LOCKED errors according to cfg.
func (a *Adapter) WithWriteTxConfig(ctx context.Context, cfg storage.WriteTxRetryConfig, fn func(tx storage.Tx) error) error {
	if a == nil || a.db == nil {
		return errors.New("sqlite: adapter is closed")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return storage.WithRetry(ctx, cfg, storage.IsBusyOrLocked, func() error {
		conn, err := a.db.Conn(ctx)
		if err != nil {
			return err
		}
		defer func() { _ = conn.Close() }()
		return runWriteTxOnce(ctx, conn, fn)
	})
}

// WithConnection pins a single *sql.Conn from the pool for the duration of fn.
func (a *Adapter) WithConnection(ctx context.Context, fn func(conn storage.Conn) error) error {
	if a == nil || a.db == nil {
		return errors.New("sqlite: adapter is closed")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	conn, err := a.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	return fn(&sqliteConn{
		conn:     conn,
		readOnly: a.readOnly,
		retry:    a.retry,
	})
}

func runWriteTxOnce(ctx context.Context, conn *sql.Conn, fn func(tx storage.Tx) error) error {
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return fmt.Errorf("sqlite: begin immediate: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			rbCtx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
			_, _ = conn.ExecContext(rbCtx, "ROLLBACK")
			cancel()
		}
	}()

	if err := fn(&sqliteTx{conn: conn}); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
		return fmt.Errorf("sqlite: commit: %w", err)
	}
	committed = true
	return nil
}

func runReadOnlyTxOnConn(ctx context.Context, conn *sql.Conn, adapterReadOnly bool, fn func(tx storage.Tx) error) error {
	if !adapterReadOnly {
		var prevQueryOnly int
		if err := conn.QueryRowContext(ctx, "PRAGMA query_only").Scan(&prevQueryOnly); err != nil {
			return fmt.Errorf("sqlite: read query_only: %w", err)
		}
		if prevQueryOnly == 0 {
			if _, err := conn.ExecContext(ctx, "PRAGMA query_only = ON"); err != nil {
				return fmt.Errorf("sqlite: enable query_only: %w", err)
			}
			defer func() {
				resetCtx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
				_, _ = conn.ExecContext(resetCtx, "PRAGMA query_only = OFF")
				cancel()
			}()
		}
	}

	if _, err := conn.ExecContext(ctx, "BEGIN DEFERRED"); err != nil {
		return fmt.Errorf("sqlite: begin deferred: %w", err)
	}
	// Always ROLLBACK read-only transactions so even a callback that tampers
	// with PRAGMA query_only can never commit mutations.
	defer func() {
		rbCtx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
		_, _ = conn.ExecContext(rbCtx, "ROLLBACK")
		cancel()
	}()

	return fn(&sqliteTx{conn: conn})
}

type sqliteConn struct {
	conn     *sql.Conn
	readOnly bool
	retry    storage.WriteTxRetryConfig
}

func (c *sqliteConn) Dialect() storage.Dialect { return storage.DialectSQLite }

func (c *sqliteConn) Ping(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	return c.conn.PingContext(ctx)
}

func (c *sqliteConn) Exec(ctx context.Context, query string, args ...any) (storage.Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	q, rewrittenArgs, err := storage.ToSQLiteSQL(query, args)
	if err != nil {
		return storage.Result{}, err
	}
	var raw sql.Result
	err = storage.WithRetry(ctx, c.retry, storage.IsBusyOrLocked, func() error {
		var execErr error
		raw, execErr = c.conn.ExecContext(ctx, q, rewrittenArgs...)
		return execErr
	})
	if err != nil {
		return storage.Result{}, err
	}
	return storage.ResultFromSQL(raw), nil
}

func (c *sqliteConn) ExecScript(ctx context.Context, script string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	return execSQLiteScript(ctx, c.conn, c.retry, script)
}

func (c *sqliteConn) Query(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	q, rewrittenArgs, err := storage.ToSQLiteSQL(query, args)
	if err != nil {
		return nil, err
	}
	var rows *sql.Rows
	err = storage.WithRetry(ctx, c.retry, storage.IsBusyOrLocked, func() error {
		var qErr error
		rows, qErr = c.conn.QueryContext(ctx, q, rewrittenArgs...)
		return qErr
	})
	if err != nil {
		return nil, err
	}
	return rows, nil
}

func (c *sqliteConn) QueryRow(ctx context.Context, query string, args ...any) *sql.Row {
	if ctx == nil {
		ctx = context.Background()
	}
	q, rewrittenArgs, err := storage.ToSQLiteSQL(query, args)
	if err != nil {
		return c.conn.QueryRowContext(ctx, "SELECT ?", errValuer{err: err})
	}
	return c.conn.QueryRowContext(ctx, q, rewrittenArgs...)
}

func (c *sqliteConn) Batch(ctx context.Context, ops []storage.BatchOp) (storage.BatchResult, error) {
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

func (c *sqliteConn) Transaction(ctx context.Context, opts *storage.TxOptions, fn func(tx storage.Tx) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if opts != nil && opts.ReadOnly {
		return runReadOnlyTxOnConn(ctx, c.conn, c.readOnly, fn)
	}
	return storage.WithRetry(ctx, c.retry, storage.IsBusyOrLocked, func() error {
		return runWriteTxOnce(ctx, c.conn, fn)
	})
}

type sqliteTx struct {
	conn *sql.Conn
}

func (t *sqliteTx) Dialect() storage.Dialect { return storage.DialectSQLite }

func (t *sqliteTx) Exec(ctx context.Context, query string, args ...any) (storage.Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	q, rewrittenArgs, err := storage.ToSQLiteSQL(query, args)
	if err != nil {
		return storage.Result{}, err
	}
	raw, err := t.conn.ExecContext(ctx, q, rewrittenArgs...)
	if err != nil {
		return storage.Result{}, err
	}
	return storage.ResultFromSQL(raw), nil
}

func (t *sqliteTx) ExecScript(ctx context.Context, script string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(script) == "" {
		return nil
	}
	_, err := t.conn.ExecContext(ctx, script)
	return err
}

func (t *sqliteTx) Query(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	q, rewrittenArgs, err := storage.ToSQLiteSQL(query, args)
	if err != nil {
		return nil, err
	}
	return t.conn.QueryContext(ctx, q, rewrittenArgs...)
}

func (t *sqliteTx) QueryRow(ctx context.Context, query string, args ...any) *sql.Row {
	if ctx == nil {
		ctx = context.Background()
	}
	q, rewrittenArgs, err := storage.ToSQLiteSQL(query, args)
	if err != nil {
		return t.conn.QueryRowContext(ctx, "SELECT ?", errValuer{err: err})
	}
	return t.conn.QueryRowContext(ctx, q, rewrittenArgs...)
}

func (t *sqliteTx) Savepoint(ctx context.Context, name string, fn func(tx storage.Tx) error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := storage.ValidateIdentifier(name); err != nil {
		return fmt.Errorf("sqlite: savepoint name: %w", err)
	}
	if _, err := t.conn.ExecContext(ctx, "SAVEPOINT "+name); err != nil {
		return fmt.Errorf("sqlite: savepoint %s: %w", name, err)
	}
	released := false
	defer func() {
		if !released {
			rbCtx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
			_, _ = t.conn.ExecContext(rbCtx, "ROLLBACK TO SAVEPOINT "+name)
			_, _ = t.conn.ExecContext(rbCtx, "RELEASE SAVEPOINT "+name)
			cancel()
		}
	}()
	if err := fn(t); err != nil {
		rbCtx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
		_, rbErr := t.conn.ExecContext(rbCtx, "ROLLBACK TO SAVEPOINT "+name)
		_, relErr := t.conn.ExecContext(rbCtx, "RELEASE SAVEPOINT "+name)
		cancel()
		released = true
		if rbErr != nil || relErr != nil {
			return &savepointCleanupError{opErr: err, cleanupErr: errors.Join(rbErr, relErr)}
		}
		return err
	}
	if _, err := t.conn.ExecContext(ctx, "RELEASE SAVEPOINT "+name); err != nil {
		return fmt.Errorf("sqlite: release savepoint %s: %w", name, err)
	}
	released = true
	return nil
}

func (t *sqliteTx) Batch(ctx context.Context, ops []storage.BatchOp) (storage.BatchResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	res := storage.BatchResult{
		Results: make([]storage.Result, 0, len(ops)),
	}
	for i, op := range ops {
		q, rewrittenArgs, err := storage.ToSQLiteSQL(op.Query, op.Args)
		if err != nil {
			res.Failed++
			res.Errors = append(res.Errors, storage.BatchError{Index: i, Err: err})
			continue
		}
		var opErr error
		var raw sql.Result
		spName := batchSavepointName + "_" + strconv.Itoa(i)
		spErr := t.Savepoint(ctx, spName, func(_ storage.Tx) error {
			var execErr error
			raw, execErr = t.conn.ExecContext(ctx, q, rewrittenArgs...)
			if execErr != nil {
				opErr = execErr
				return execErr
			}
			return nil
		})
		if spErr != nil {
			var spCleanup *savepointCleanupError
			if opErr == nil || errors.As(spErr, &spCleanup) || ctx.Err() != nil || storage.IsBusyOrLocked(spErr) {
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
