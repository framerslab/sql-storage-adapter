// Package migrations implements a versioned SQL schema-migration runner over
// storage.Adapter that is wire-compatible with @framers/sql-storage-adapter's
// schema_migrations ledger on both PostgreSQL and SQLite.
package migrations

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	storage "github.com/framerslab/sql-storage-adapter/go"
)

const (
	// DefaultTable is the default migration ledger table name.
	DefaultTable = "schema_migrations"
	// DefaultChecksumColumn is the default SHA-256 hex digest column name.
	DefaultChecksumColumn = "checksum"
	// DefaultLockKey is the default PostgreSQL advisory lock key, matching
	// @framers/sql-storage-adapter.
	DefaultLockKey int64 = 724313571
	// DefaultOutsideTransactionMarker marks a migration file whose first line
	// runs outside a transaction (e.g. CREATE INDEX CONCURRENTLY on PostgreSQL
	// or VACUUM on SQLite). On PostgreSQL, marked files run under a session
	// advisory lock on one pinned connection. On SQLite, SQLite cannot hold a
	// SQL transaction across commands such as VACUUM, so multi-process callers
	// running marked SQLite migrations must serialize externally.
	DefaultOutsideTransactionMarker = "-- outside transaction"

	unlockTimeout = 5 * time.Second
)

// DefaultNamePattern matches versioned migration filenames such as
// 001_init.sql or 0001_create_users.sql, capturing the ordering number.
var DefaultNamePattern = regexp.MustCompile(`^(\d+)_[a-z0-9_]+\.sql$`)

// Int64 returns a pointer to v for use with Options.LockKey (for example,
// migrations.Int64(0) to select explicit advisory lock key 0 instead of
// DefaultLockKey).
func Int64(v int64) *int64 { return &v }

// Migration represents a single versioned SQL migration.
type Migration struct {
	Name string
	SQL  string
}

// UnknownPolicy controls how Run handles ledger rows not present in the
// migration list (for example when the database is ahead of the binary).
type UnknownPolicy string

const (
	// UnknownRefuse refuses to run when the ledger contains unknown rows (default).
	UnknownRefuse UnknownPolicy = "refuse"
	// UnknownIgnore allows Run to proceed when unknown ledger rows exist.
	UnknownIgnore UnknownPolicy = "ignore"
)

// Options configures ledger naming, locking, and safety checks for Status and Run.
type Options struct {
	// Table is the ledger table name (optionally schema-qualified on Postgres).
	// Default: "schema_migrations".
	Table string
	// ChecksumColumn is the column storing each file's lowercase hex SHA-256.
	// Default: "checksum".
	ChecksumColumn string
	// LockKey is the numeric PostgreSQL advisory lock key. When nil, defaults
	// to DefaultLockKey (724313571). Pass Int64(0) to explicitly use lock key 0.
	// Ignored when LockKeyText is non-empty.
	LockKey *int64
	// LockKeyText, when non-empty, hashes the string with PostgreSQL hashtext()
	// as the advisory lock key instead of using LockKey.
	LockKeyText string
	// UnknownPolicy controls handling of unknown ledger rows. Default: UnknownRefuse.
	UnknownPolicy UnknownPolicy
	// OutsideTransactionMarker is the exact trimmed first line that opts a
	// migration out of running inside a transaction. Default: "-- outside transaction".
	OutsideTransactionMarker string
}

// Report summarises the result of Status or Run.
type Report struct {
	Applied []string
	Skipped []string
	Pending []string
	Changed []string
	Unknown []string
}

// ReadOptions configures ReadDir and ReadFS.
type ReadOptions struct {
	// Dialect reads "<dir>/<dialect>" when that subdirectory exists, falling back
	// to "<dir>".
	Dialect storage.Dialect
	// NamePattern overrides DefaultNamePattern. Its first capture group must
	// extract the numeric migration order.
	NamePattern *regexp.Regexp
}

type lockConfig struct {
	xactSQL    string
	sessionSQL string
	unlockSQL  string
	arg        any
}

type resolvedOptions struct {
	table          string
	checksumColumn string
	lock           *lockConfig
	unknown        UnknownPolicy
	marker         string
	dialect        storage.Dialect
}

type migrationWithChecksum struct {
	Migration
	checksum string
}

type sqlStateError interface {
	SQLState() string
}

type sessionDiscarder interface {
	Discard(ctx context.Context) error
}

// SHA256Hex computes the lowercase hex SHA-256 digest of text's exact UTF-8 bytes.
func SHA256Hex(text string) string {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:])
}

// ReadDir reads versioned .sql migrations from a directory on disk in numeric order.
func ReadDir(dir string, opts ReadOptions) ([]Migration, error) {
	info, err := os.Stat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("migrations: %q is not a directory", dir)
	}
	return ReadFS(os.DirFS(dir), ".", opts)
}

// ReadFS reads versioned .sql migrations from an fs.FS (including //go:embed
// filesystems) in numeric order. Non-.sql files and directories are ignored;
// malformed .sql filenames or duplicate numeric prefixes are rejected.
func ReadFS(fsys fs.FS, dir string, opts ReadOptions) ([]Migration, error) {
	if fsys == nil {
		return nil, errors.New("migrations: filesystem is nil")
	}
	folder := "."
	if dir != "" {
		folder = path.Clean(strings.ReplaceAll(dir, "\\", "/"))
	}

	if opts.Dialect != "" {
		sub := path.Join(folder, string(opts.Dialect))
		if info, err := fs.Stat(fsys, sub); err == nil && info.IsDir() {
			folder = sub
		}
	}

	pattern := opts.NamePattern
	if pattern == nil {
		pattern = DefaultNamePattern
	}

	dirEntries, err := fs.ReadDir(fsys, folder)
	if err != nil {
		return nil, err
	}

	type parsedEntry struct {
		name string
		num  int64
	}
	seenNums := make(map[int64]string)
	var entries []parsedEntry

	for _, de := range dirEntries {
		if de.IsDir() {
			continue
		}
		name := de.Name()
		if !strings.HasSuffix(name, ".sql") {
			continue
		}
		matches := pattern.FindStringSubmatch(name)
		if len(matches) < 2 {
			return nil, fmt.Errorf("migrations: %s: filename must match %s", name, pattern.String())
		}
		num, parseErr := strconv.ParseInt(matches[1], 10, 64)
		if parseErr != nil {
			return nil, fmt.Errorf("migrations: %s: invalid migration number %q: %w", name, matches[1], parseErr)
		}
		if prev, exists := seenNums[num]; exists {
			return nil, fmt.Errorf("migrations: %s: migration number %d is used twice (also %s)", name, num, prev)
		}
		seenNums[num] = name
		entries = append(entries, parsedEntry{name: name, num: num})
	}

	sort.Slice(entries, func(i, j int) bool {
		if entries[i].num != entries[j].num {
			return entries[i].num < entries[j].num
		}
		return entries[i].name < entries[j].name
	})

	out := make([]Migration, 0, len(entries))
	for _, entry := range entries {
		data, readErr := fs.ReadFile(fsys, path.Join(folder, entry.name))
		if readErr != nil {
			return nil, fmt.Errorf("migrations: read %s: %w", entry.name, readErr)
		}
		out = append(out, Migration{
			Name: entry.name,
			SQL:  string(data),
		})
	}
	return out, nil
}

func resolveOptions(adapter storage.Adapter, opts Options) (*resolvedOptions, error) {
	if adapter == nil {
		return nil, errors.New("migrations: adapter is nil")
	}
	table := opts.Table
	if table == "" {
		table = DefaultTable
	}
	if err := storage.ValidateQualifiedIdentifier(table); err != nil {
		return nil, fmt.Errorf("migrations: table: %w", err)
	}

	checksumCol := opts.ChecksumColumn
	if checksumCol == "" {
		checksumCol = DefaultChecksumColumn
	}
	if err := storage.ValidateIdentifier(checksumCol); err != nil {
		return nil, fmt.Errorf("migrations: checksumColumn: %w", err)
	}

	unknownPolicy := opts.UnknownPolicy
	if unknownPolicy == "" {
		unknownPolicy = UnknownRefuse
	}
	if unknownPolicy != UnknownRefuse && unknownPolicy != UnknownIgnore {
		return nil, fmt.Errorf("migrations: unknownPolicy must be %q or %q, got %q", UnknownRefuse, UnknownIgnore, unknownPolicy)
	}

	marker := opts.OutsideTransactionMarker
	if marker == "" {
		marker = DefaultOutsideTransactionMarker
	}

	dialect := adapter.Dialect()
	var lock *lockConfig
	if dialect == storage.DialectPostgres {
		if opts.LockKeyText != "" {
			lock = &lockConfig{
				xactSQL:    "SELECT pg_advisory_xact_lock(hashtext($1))",
				sessionSQL: "SELECT pg_advisory_lock(hashtext($1))",
				unlockSQL:  "SELECT pg_advisory_unlock(hashtext($1))",
				arg:        opts.LockKeyText,
			}
		} else {
			key := DefaultLockKey
			if opts.LockKey != nil {
				key = *opts.LockKey
			}
			lock = &lockConfig{
				xactSQL:    "SELECT pg_advisory_xact_lock($1)",
				sessionSQL: "SELECT pg_advisory_lock($1)",
				unlockSQL:  "SELECT pg_advisory_unlock($1)",
				arg:        key,
			}
		}
	}

	return &resolvedOptions{
		table:          table,
		checksumColumn: checksumCol,
		lock:           lock,
		unknown:        unknownPolicy,
		marker:         marker,
		dialect:        dialect,
	}, nil
}

func ledgerDDL(r *resolvedOptions) string {
	if r.dialect == storage.DialectPostgres {
		return fmt.Sprintf(
			"CREATE TABLE IF NOT EXISTS %s (name TEXT PRIMARY KEY, %s TEXT NOT NULL, applied_at TIMESTAMPTZ NOT NULL DEFAULT now())",
			r.table, r.checksumColumn,
		)
	}
	return fmt.Sprintf(
		"CREATE TABLE IF NOT EXISTS %s (name TEXT PRIMARY KEY, %s TEXT NOT NULL, applied_at TEXT NOT NULL DEFAULT (strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now')))",
		r.table, r.checksumColumn,
	)
}

func inLockedTx(ctx context.Context, adapter storage.Adapter, r *resolvedOptions, work func(tx storage.Tx) error) error {
	return adapter.WithWriteTx(ctx, func(tx storage.Tx) error {
		if r.lock != nil {
			if _, err := tx.Exec(ctx, r.lock.xactSQL, r.lock.arg); err != nil {
				return fmt.Errorf("acquire advisory transaction lock: %w", err)
			}
		}
		return work(tx)
	})
}

func ensureLedger(ctx context.Context, adapter storage.Adapter, r *resolvedOptions) error {
	return inLockedTx(ctx, adapter, r, func(tx storage.Tx) error {
		return tx.ExecScript(ctx, ledgerDDL(r))
	})
}

func readLedgerRows(ctx context.Context, exec storage.Executor, r *resolvedOptions) (map[string]string, error) {
	rows, err := exec.Query(ctx, fmt.Sprintf("SELECT name, %s FROM %s", r.checksumColumn, r.table))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := make(map[string]string)
	for rows.Next() {
		var name, checksum string
		if scanErr := rows.Scan(&name, &checksum); scanErr != nil {
			return nil, scanErr
		}
		out[name] = checksum
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func withChecksums(list []Migration) []migrationWithChecksum {
	out := make([]migrationWithChecksum, len(list))
	for i, m := range list {
		out[i] = migrationWithChecksum{
			Migration: m,
			checksum:  SHA256Hex(m.SQL),
		}
	}
	return out
}

func compareLedger(list []migrationWithChecksum, ledger map[string]string) Report {
	var report Report
	carried := make(map[string]struct{}, len(list))
	for _, m := range list {
		carried[m.Name] = struct{}{}
		recorded, ok := ledger[m.Name]
		switch {
		case !ok:
			report.Pending = append(report.Pending, m.Name)
		case recorded != m.checksum:
			report.Changed = append(report.Changed, m.Name)
		default:
			report.Applied = append(report.Applied, m.Name)
		}
	}
	for name := range ledger {
		if _, ok := carried[name]; !ok {
			report.Unknown = append(report.Unknown, name)
		}
	}
	sort.Strings(report.Unknown)
	return report
}

func validateLedgerState(state Report, unknownPolicy UnknownPolicy) error {
	if len(state.Changed) > 0 {
		return fmt.Errorf(
			"migrations: applied migrations differ from files given: %s (an applied migration must never change)",
			strings.Join(state.Changed, ", "),
		)
	}
	if len(state.Unknown) > 0 && unknownPolicy == UnknownRefuse {
		return fmt.Errorf(
			"migrations: database has applied migrations missing from list: %s (run newer code or set UnknownPolicy to UnknownIgnore)",
			strings.Join(state.Unknown, ", "),
		)
	}
	return nil
}

// leadingTwoKeywords returns the first two uppercase SQL keywords of stmt past
// leading whitespace and comments (respecting nested block comments on Postgres).
func leadingTwoKeywords(stmt string, dialect storage.Dialect) (string, string) {
	n := len(stmt)
	i := 0
	skipTrivia := func() {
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
				i = n
				return
			}
			if c == '/' && i+1 < n && stmt[i+1] == '*' {
				i += 2
				depth := 1
				for i < n && depth > 0 {
					if dialect == storage.DialectPostgres && i+1 < n && stmt[i] == '/' && stmt[i+1] == '*' {
						depth++
						i += 2
					} else if i+1 < n && stmt[i] == '*' && stmt[i+1] == '/' {
						depth--
						i += 2
					} else {
						i++
					}
				}
				continue
			}
			break
		}
	}
	readWord := func() string {
		skipTrivia()
		start := i
		for i < n && ((stmt[i] >= 'A' && stmt[i] <= 'Z') || (stmt[i] >= 'a' && stmt[i] <= 'z') || stmt[i] == '_') {
			i++
		}
		return strings.ToUpper(stmt[start:i])
	}
	first := readWord()
	if first == "" {
		return "", ""
	}
	return first, readWord()
}

// rejectTransactionControlStatements rejects top-level transaction-boundary
// commands inside a transactional migration script before any SQL runs, so an
// unmarked migration cannot prematurely commit or end the runner's transaction.
func rejectTransactionControlStatements(sqlText string, dialect storage.Dialect) error {
	for _, stmt := range storage.SplitSQLStatements(sqlText, dialect) {
		first, second := leadingTwoKeywords(stmt, dialect)
		switch first {
		case "BEGIN":
			if second == "ATOMIC" {
				continue
			}
			return fmt.Errorf("contains top-level transaction control (%s); remove explicit transaction statements or mark the file with %s", first, DefaultOutsideTransactionMarker)
		case "COMMIT", "END":
			return fmt.Errorf("contains top-level transaction control (%s); remove explicit transaction statements or mark the file with %s", first, DefaultOutsideTransactionMarker)
		case "ROLLBACK":
			// ROLLBACK TO [SAVEPOINT] stays inside the current transaction.
			if second == "TO" {
				continue
			}
			return fmt.Errorf("contains top-level transaction control (%s); remove explicit transaction statements or mark the file with %s", first, DefaultOutsideTransactionMarker)
		case "START":
			if second == "TRANSACTION" {
				return fmt.Errorf("contains top-level transaction control (START TRANSACTION); remove explicit transaction statements or mark the file with %s", DefaultOutsideTransactionMarker)
			}
		case "PREPARE":
			if second == "TRANSACTION" {
				return fmt.Errorf("contains top-level transaction control (PREPARE TRANSACTION); remove explicit transaction statements or mark the file with %s", DefaultOutsideTransactionMarker)
			}
		}
	}
	return nil
}

// Status compares migrations against the ledger without applying any
// migrations. It creates the ledger table if missing.
func Status(ctx context.Context, adapter storage.Adapter, list []Migration, opts Options) (Report, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	r, err := resolveOptions(adapter, opts)
	if err != nil {
		return Report{}, err
	}
	if err := ensureLedger(ctx, adapter, r); err != nil {
		return Report{}, err
	}
	ledger, err := readLedgerRows(ctx, adapter, r)
	if err != nil {
		return Report{}, err
	}
	return compareLedger(withChecksums(list), ledger), nil
}

// Run applies every pending migration in list order. Each migration runs in
// its own locked transaction (pg_advisory_xact_lock on PostgreSQL, WithWriteTx
// on SQLite) unless its trimmed first line equals OutsideTransactionMarker, in
// which case it runs outside a transaction (holding a session advisory lock on
// a pinned connection on PostgreSQL; on SQLite, callers running multiple OS
// processes must serialize outside-transaction migrations externally).
//
// Run refuses to start if any already-applied migration's checksum changed, or
// if unknown rows exist in the ledger when UnknownPolicy is UnknownRefuse, and
// re-checks the ledger state under the lock before applying each migration.
func Run(ctx context.Context, adapter storage.Adapter, list []Migration, opts Options) (Report, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	r, err := resolveOptions(adapter, opts)
	if err != nil {
		return Report{}, err
	}
	hashed := withChecksums(list)
	if err := ensureLedger(ctx, adapter, r); err != nil {
		return Report{}, err
	}

	ledger, err := readLedgerRows(ctx, adapter, r)
	if err != nil {
		return Report{}, err
	}
	before := compareLedger(hashed, ledger)
	if err := validateLedgerState(before, r.unknown); err != nil {
		return Report{}, err
	}

	report := Report{
		Skipped: slices.Clone(before.Applied),
		Unknown: slices.Clone(before.Unknown),
	}
	pendingSet := make(map[string]struct{}, len(before.Pending))
	for _, name := range before.Pending {
		pendingSet[name] = struct{}{}
	}

	for _, m := range hashed {
		if _, isPending := pendingSet[m.Name]; !isPending {
			continue
		}
		var applied bool
		var applyErr error
		if isOutsideTransaction(m.SQL, r.marker) {
			applied, applyErr = applyOutside(ctx, adapter, r, hashed, m)
		} else {
			if txCtrlErr := rejectTransactionControlStatements(m.SQL, r.dialect); txCtrlErr != nil {
				return report, fmt.Errorf("migration %s failed: %w", m.Name, txCtrlErr)
			}
			applied, applyErr = applyInside(ctx, adapter, r, hashed, m)
		}
		if applyErr != nil {
			return report, fmt.Errorf("migration %s failed: %w", m.Name, applyErr)
		}
		if applied {
			report.Applied = append(report.Applied, m.Name)
		} else {
			report.Skipped = append(report.Skipped, m.Name)
		}
	}
	return report, nil
}

func isOutsideTransaction(sqlText, marker string) bool {
	firstLine := sqlText
	if idx := strings.IndexByte(sqlText, '\n'); idx >= 0 {
		firstLine = sqlText[:idx]
	}
	return strings.TrimSpace(firstLine) == marker
}

func checkUnderLock(ctx context.Context, exec storage.Executor, r *resolvedOptions, all []migrationWithChecksum, m migrationWithChecksum) (alreadyApplied bool, err error) {
	ledger, err := readLedgerRows(ctx, exec, r)
	if err != nil {
		return false, err
	}
	state := compareLedger(all, ledger)
	if err := validateLedgerState(state, r.unknown); err != nil {
		return false, err
	}
	if checksum, ok := ledger[m.Name]; ok {
		if checksum != m.checksum {
			return false, fmt.Errorf("applied with checksum %s and now reads %s", checksum, m.checksum)
		}
		return true, nil
	}
	return false, nil
}

func recordMigration(ctx context.Context, exec storage.Executor, r *resolvedOptions, m migrationWithChecksum) error {
	res, err := exec.Exec(ctx, fmt.Sprintf("INSERT INTO %s (name, %s) VALUES (?, ?)", r.table, r.checksumColumn), m.Name, m.checksum)
	if err != nil {
		return err
	}
	if res.RowsAffected != 1 {
		return fmt.Errorf("ledger insert into %s for %q affected %d rows (expected 1)", r.table, m.Name, res.RowsAffected)
	}
	return nil
}

func applyInside(ctx context.Context, adapter storage.Adapter, r *resolvedOptions, all []migrationWithChecksum, m migrationWithChecksum) (bool, error) {
	applied := false
	err := inLockedTx(ctx, adapter, r, func(tx storage.Tx) error {
		applied = false
		already, err := checkUnderLock(ctx, tx, r, all, m)
		if err != nil || already {
			return err
		}
		if err := tx.ExecScript(ctx, m.SQL); err != nil {
			return err
		}
		if err := recordMigration(ctx, tx, r, m); err != nil {
			return err
		}
		applied = true
		return nil
	})
	return applied, err
}

func applyOutside(ctx context.Context, adapter storage.Adapter, r *resolvedOptions, all []migrationWithChecksum, m migrationWithChecksum) (bool, error) {
	runWork := func(exec storage.Executor) (bool, error) {
		already, err := checkUnderLock(ctx, exec, r, all, m)
		if err != nil || already {
			return false, err
		}
		if err := exec.ExecScript(ctx, m.SQL); err != nil {
			return false, err
		}
		if err := recordMigration(ctx, exec, r, m); err != nil {
			return false, fmt.Errorf("script executed outside transaction, but recording ledger row failed: %w", err)
		}
		return true, nil
	}

	if r.lock == nil {
		return runWork(adapter)
	}

	var applied bool
	err := adapter.WithConnection(ctx, func(conn storage.Conn) (retErr error) {
		if _, err := conn.Exec(ctx, r.lock.sessionSQL, r.lock.arg); err != nil {
			return fmt.Errorf("acquire session advisory lock: %w", err)
		}
		defer func() {
			uCtx, cancel := context.WithTimeout(context.Background(), unlockTimeout)
			defer cancel()
			if retErr != nil {
				// Clear any aborted transaction a failing script may have left
				// open so pg_advisory_unlock can run on the session.
				_, _ = conn.Exec(uCtx, "ROLLBACK")
			}
			var unlocked bool
			uErr := conn.QueryRow(uCtx, r.lock.unlockSQL, r.lock.arg).Scan(&unlocked)
			if uErr != nil || !unlocked {
				// Destroy the physical session so PostgreSQL drops the session
				// advisory lock instead of returning a locked connection to the pool.
				if d, ok := conn.(sessionDiscarder); ok {
					_ = d.Discard(uCtx)
				}
				if uErr != nil {
					retErr = errors.Join(retErr, fmt.Errorf("release session advisory lock: %w", uErr))
				} else {
					retErr = errors.Join(retErr, errors.New("release session advisory lock: pg_advisory_unlock returned false"))
				}
			}
		}()
		var workErr error
		applied, workErr = runWork(conn)
		return workErr
	})
	return applied, err
}

func isDuplicateColumnError(err error, dialect storage.Dialect) bool {
	if err == nil {
		return false
	}
	if dialect == storage.DialectPostgres {
		var se sqlStateError
		if errors.As(err, &se) {
			return se.SQLState() == "42701"
		}
		msg := strings.ToLower(err.Error())
		return strings.Contains(msg, "sqlstate 42701") || strings.Contains(msg, "already exists")
	}
	return strings.Contains(strings.ToLower(err.Error()), "duplicate column name")
}

func validatePostgresIdentLength(what, ident string) error {
	if len(ident) > storage.MaxSegmentLength {
		return fmt.Errorf("migrations: PostgreSQL %s %q exceeds %d bytes (NAMEDATALEN - 1)", what, ident, storage.MaxSegmentLength)
	}
	return nil
}

// EnsureColumnExists adds column with definition to table when it does not
// already exist, returning true when this call added the column and false when
// it already existed (including when another concurrent caller added it first).
// Works on any storage.Executor (Adapter, Conn, or Tx). On PostgreSQL, table
// may be schema-qualified ("app.notes").
func EnsureColumnExists(ctx context.Context, exec storage.Executor, table, column, definition string) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if exec == nil {
		return false, errors.New("migrations: executor is nil")
	}
	if err := storage.ValidateIdentifier(column); err != nil {
		return false, fmt.Errorf("migrations: column: %w", err)
	}
	if strings.TrimSpace(definition) == "" {
		return false, errors.New("migrations: column definition is required")
	}

	if exec.Dialect() == storage.DialectPostgres {
		schema, name, err := storage.SplitQualifiedIdentifier(table)
		if err != nil {
			return false, fmt.Errorf("migrations: table: %w", err)
		}
		if schema != "" {
			if err := validatePostgresIdentLength("schema", schema); err != nil {
				return false, err
			}
		}
		if err := validatePostgresIdentLength("table", name); err != nil {
			return false, err
		}
		if err := validatePostgresIdentLength("column", column); err != nil {
			return false, err
		}

		var found int
		err = exec.QueryRow(
			ctx,
			`SELECT 1 FROM information_schema.columns
			 WHERE table_schema = COALESCE(NULLIF($1, ''), current_schema())
			   AND table_name = lower($2)
			   AND column_name = lower($3)
			 LIMIT 1`,
			strings.ToLower(schema), name, column,
		).Scan(&found)
		if err == nil {
			return false, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
		tableRef := name
		if schema != "" {
			tableRef = schema + "." + name
		}
		alterSQL := fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", tableRef, column, definition)
		var alterErr error
		if tx, ok := exec.(storage.Tx); ok {
			// Isolate ALTER TABLE inside a savepoint so a concurrent 42701
			// (duplicate_column) never leaves the caller's Postgres tx aborted (25P02).
			alterErr = tx.Savepoint(ctx, "storage_adapter_ensure_col", func(sp storage.Tx) error {
				_, err := sp.Exec(ctx, alterSQL)
				return err
			})
		} else {
			_, alterErr = exec.Exec(ctx, alterSQL)
		}
		if alterErr != nil {
			if isDuplicateColumnError(alterErr, storage.DialectPostgres) {
				return false, nil
			}
			return false, alterErr
		}
		return true, nil
	}

	if err := storage.ValidateIdentifier(table); err != nil {
		return false, fmt.Errorf("migrations: table: %w", err)
	}
	rows, err := exec.Query(ctx, "SELECT name FROM pragma_table_info(?)", table)
	if err != nil {
		return false, err
	}
	exists := false
	for rows.Next() {
		var existing string
		if scanErr := rows.Scan(&existing); scanErr != nil {
			_ = rows.Close()
			return false, scanErr
		}
		if strings.EqualFold(existing, column) {
			exists = true
		}
	}
	closeErr := rows.Close()
	if err := rows.Err(); err != nil {
		return false, err
	}
	if closeErr != nil {
		return false, closeErr
	}
	if exists {
		return false, nil
	}
	if _, err := exec.Exec(ctx, fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", table, column, definition)); err != nil {
		if isDuplicateColumnError(err, storage.DialectSQLite) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// TableOrViewExists reports whether a table or view named name exists.
// Works on any storage.Executor (Adapter, Conn, or Tx). On PostgreSQL, name
// may be schema-qualified ("app.notes"); unqualified names are checked against
// current_schema().
func TableOrViewExists(ctx context.Context, exec storage.Executor, name string) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if exec == nil {
		return false, errors.New("migrations: executor is nil")
	}

	if exec.Dialect() == storage.DialectPostgres {
		schema, ident, err := storage.SplitQualifiedIdentifier(name)
		if err != nil {
			return false, fmt.Errorf("migrations: table or view name: %w", err)
		}
		if schema != "" {
			if err := validatePostgresIdentLength("schema", schema); err != nil {
				return false, err
			}
		}
		if err := validatePostgresIdentLength("table or view", ident); err != nil {
			return false, err
		}

		var found int
		err = exec.QueryRow(
			ctx,
			`SELECT 1 FROM information_schema.tables
			 WHERE table_schema = COALESCE(NULLIF($1, ''), current_schema())
			   AND table_name = lower($2)
			   AND table_type IN ('BASE TABLE', 'VIEW')
			 LIMIT 1`,
			strings.ToLower(schema), ident,
		).Scan(&found)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return found == 1, nil
	}

	if err := storage.ValidateIdentifier(name); err != nil {
		return false, fmt.Errorf("migrations: table or view name: %w", err)
	}
	var found int
	err := exec.QueryRow(
		ctx,
		"SELECT 1 FROM sqlite_schema WHERE type IN ('table', 'view') AND lower(name) = lower(?) LIMIT 1",
		name,
	).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return found == 1, nil
}
