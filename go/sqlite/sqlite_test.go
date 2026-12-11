package sqlite_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	storage "github.com/framerslab/sql-storage-adapter/go"
	"github.com/framerslab/sql-storage-adapter/go/sqlite"
)

func TestOpenFileWALAndCapabilities(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "app.sqlite3")

	adapter, err := sqlite.Open(ctx, sqlite.Options{FilePath: dbPath})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = adapter.Close() }()

	if adapter.Dialect() != storage.DialectSQLite {
		t.Fatalf("Dialect = %q, want sqlite", adapter.Dialect())
	}
	if adapter.Kind() != "sqlite" {
		t.Fatalf("Kind = %q, want sqlite", adapter.Kind())
	}
	if !adapter.HasCapability(storage.CapWAL) || !adapter.HasCapability(storage.CapPersistence) || !adapter.HasCapability(storage.CapLocks) {
		t.Fatalf("expected WAL, persistence, and locks capabilities on file DB: %#v", adapter.Capabilities())
	}

	// Mutating Capabilities() map must not affect internal adapter state.
	caps := adapter.Capabilities()
	caps[storage.CapWAL] = false
	if !adapter.HasCapability(storage.CapWAL) {
		t.Fatal("mutating returned Capabilities map corrupted adapter state")
	}

	var mode string
	if err := adapter.QueryRow(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
		t.Fatalf("PRAGMA journal_mode: %v", err)
	}
	if !strings.EqualFold(mode, "wal") {
		t.Fatalf("journal_mode = %q, want wal", mode)
	}

	var syncMode int
	if err := adapter.QueryRow(ctx, "PRAGMA synchronous").Scan(&syncMode); err != nil {
		t.Fatalf("PRAGMA synchronous: %v", err)
	}
	if syncMode != 1 { // NORMAL = 1
		t.Fatalf("synchronous = %d, want 1 (NORMAL)", syncMode)
	}
}

func TestOpenInMemoryAndSegmentPath(t *testing.T) {
	ctx := context.Background()

	mem, err := sqlite.Open(ctx, sqlite.Options{FilePath: ":memory:"})
	if err != nil {
		t.Fatalf("Open :memory:: %v", err)
	}
	defer func() { _ = mem.Close() }()
	if mem.HasCapability(storage.CapPersistence) || mem.HasCapability(storage.CapWAL) {
		t.Fatalf("in-memory DB should not report persistence or WAL: %#v", mem.Capabilities())
	}

	dir := t.TempDir()
	base := filepath.Join(dir, "app.sqlite3")
	seg, err := sqlite.Open(ctx, sqlite.Options{FilePath: base, Segment: "tenant_a"})
	if err != nil {
		t.Fatalf("Open segmented: %v", err)
	}
	if err := seg.ExecScript(ctx, "CREATE TABLE items (id INTEGER PRIMARY KEY, name TEXT NOT NULL)"); err != nil {
		t.Fatalf("ExecScript: %v", err)
	}
	if _, err := seg.Exec(ctx, "INSERT INTO items (name) VALUES (?)", "alpha"); err != nil {
		t.Fatalf("Exec: %v", err)
	}
	_ = seg.Close()

	wantPath := filepath.Join(dir, "app-tenant_a.sqlite3")
	if _, err := os.Stat(wantPath); err != nil {
		t.Fatalf("expected segmented file at %s: %v", wantPath, err)
	}
	if _, err := os.Stat(base); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected unsegmented base path %s not to exist", base)
	}
}

func TestPlaceholdersAndUniqueViolation(t *testing.T) {
	ctx := context.Background()
	adapter, err := sqlite.Open(ctx, sqlite.Options{FilePath: ":memory:"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = adapter.Close() }()

	if err := adapter.ExecScript(ctx, "CREATE TABLE users (id INTEGER PRIMARY KEY, email TEXT NOT NULL UNIQUE, note TEXT)"); err != nil {
		t.Fatalf("create table: %v", err)
	}

	res, err := adapter.Exec(ctx, "INSERT INTO users (email, note) VALUES ($1, $2 || '-' || $1)", "a@example.com", "hi")
	if err != nil {
		t.Fatalf("insert with repeated $1: %v", err)
	}
	if res.RowsAffected != 1 || !res.HasLastInsertID || res.LastInsertID != 1 {
		t.Fatalf("unexpected result: %#v", res)
	}

	var b, a, b2 string
	if err := adapter.QueryRow(ctx, "SELECT $2, $1, $2", "A", "B").Scan(&b, &a, &b2); err != nil {
		t.Fatalf("QueryRow reordered $n: %v", err)
	}
	if b != "B" || a != "A" || b2 != "B" {
		t.Fatalf("got (%q, %q, %q), want (B, A, B)", b, a, b2)
	}

	// Mixed ? and $n must be rejected in Exec, Query, and QueryRow.
	if _, err := adapter.Exec(ctx, "INSERT INTO users (email, note) VALUES (?, $1)", "x@example.com"); err == nil {
		t.Fatal("expected error for mixed ? and $n in Exec")
	}
	if _, err := adapter.Query(ctx, "SELECT ?, $1", 1); err == nil {
		t.Fatal("expected error for mixed ? and $n in Query")
	}
	var dummy int
	if err := adapter.QueryRow(ctx, "SELECT ?, $1", 1).Scan(&dummy); err == nil || !strings.Contains(err.Error(), "mixes") {
		t.Fatalf("expected mixed placeholder error from QueryRow.Scan, got: %v", err)
	}

	// Duplicate email triggers IsUniqueViolation.
	_, err = adapter.Exec(ctx, "INSERT INTO users (email) VALUES (?)", "a@example.com")
	if err == nil || !storage.IsUniqueViolation(err) {
		t.Fatalf("expected unique violation error, got: %v", err)
	}
}

func TestReadOnlyTransactionRefusesWritesWithoutPoisoningPool(t *testing.T) {
	ctx := context.Background()
	adapter, err := sqlite.Open(ctx, sqlite.Options{FilePath: filepath.Join(t.TempDir(), "ro.sqlite3")})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = adapter.Close() }()

	if err := adapter.ExecScript(ctx, "CREATE TABLE notes (id INTEGER PRIMARY KEY, body TEXT NOT NULL)"); err != nil {
		t.Fatalf("create table: %v", err)
	}
	if _, err := adapter.Exec(ctx, "INSERT INTO notes (id, body) VALUES (1, 'initial')"); err != nil {
		t.Fatalf("seed insert: %v", err)
	}

	// Read succeeds inside read-only tx; write fails.
	err = adapter.Transaction(ctx, &storage.TxOptions{ReadOnly: true}, func(tx storage.Tx) error {
		var body string
		if err := tx.QueryRow(ctx, "SELECT body FROM notes WHERE id = 1").Scan(&body); err != nil {
			return err
		}
		if body != "initial" {
			t.Fatalf("body = %q, want initial", body)
		}
		_, writeErr := tx.Exec(ctx, "INSERT INTO notes (id, body) VALUES (2, 'should fail')")
		if writeErr == nil {
			t.Fatal("expected write inside read-only tx to fail")
		}
		return writeErr
	})
	if err == nil {
		t.Fatal("expected read-only transaction to return write error")
	}

	// Subsequent writes on the same adapter MUST succeed (PRAGMA query_only reset).
	if _, err := adapter.Exec(ctx, "INSERT INTO notes (id, body) VALUES (2, 'after ro tx')"); err != nil {
		t.Fatalf("subsequent write after read-only tx failed (pool poisoned?): %v", err)
	}
	var count int
	if err := adapter.QueryRow(ctx, "SELECT COUNT(*) FROM notes").Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 2 {
		t.Fatalf("count = %d, want 2", count)
	}
}

func TestNestedSavepointsAndPanicRollback(t *testing.T) {
	ctx := context.Background()
	adapter, err := sqlite.Open(ctx, sqlite.Options{FilePath: ":memory:"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = adapter.Close() }()

	if err := adapter.ExecScript(ctx, "CREATE TABLE items (id INTEGER PRIMARY KEY, val TEXT)"); err != nil {
		t.Fatalf("create table: %v", err)
	}

	err = adapter.Transaction(ctx, nil, func(tx storage.Tx) error {
		if _, err := tx.Exec(ctx, "INSERT INTO items (id, val) VALUES (1, 'outer')"); err != nil {
			return err
		}
		if err := tx.Savepoint(ctx, "sp_keep", func(tx storage.Tx) error {
			if _, err := tx.Exec(ctx, "INSERT INTO items (id, val) VALUES (2, 'inner_keep')"); err != nil {
				return err
			}
			_ = tx.Savepoint(ctx, "sp_drop", func(tx storage.Tx) error {
				if _, err := tx.Exec(ctx, "INSERT INTO items (id, val) VALUES (3, 'inner_drop')"); err != nil {
					return err
				}
				return errors.New("rollback inner_drop")
			})
			return nil
		}); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Transaction: %v", err)
	}

	var count int
	if err := adapter.QueryRow(ctx, "SELECT COUNT(*) FROM items").Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 2 {
		t.Fatalf("count = %d, want 2 (id 1 and 2 committed, id 3 rolled back)", count)
	}

	// Panic inside Transaction must roll back cleanly and re-panic.
	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Fatal("expected panic to propagate")
			}
		}()
		_ = adapter.Transaction(ctx, nil, func(tx storage.Tx) error {
			_, _ = tx.Exec(ctx, "INSERT INTO items (id, val) VALUES (99, 'panicked')")
			panic("boom")
		})
	}()

	if err := adapter.QueryRow(ctx, "SELECT COUNT(*) FROM items WHERE id = 99").Scan(&count); err != nil {
		t.Fatalf("count after panic: %v", err)
	}
	if count != 0 {
		t.Fatalf("panicked transaction was not rolled back")
	}

	// If Savepoint's context cancels right before RELEASE SAVEPOINT, Savepoint
	// must roll back its writes so the outer transaction commits only outer work.
	if err := adapter.Transaction(ctx, nil, func(tx storage.Tx) error {
		if _, err := tx.Exec(ctx, "INSERT INTO items (id, val) VALUES (10, 'outer')"); err != nil {
			return err
		}
		spCtx, cancelSp := context.WithCancel(ctx)
		defer cancelSp()
		spErr := tx.Savepoint(spCtx, "sp_cancel", func(spTx storage.Tx) error {
			if _, err := spTx.Exec(spCtx, "INSERT INTO items (id, val) VALUES (11, 'inner')"); err != nil {
				return err
			}
			cancelSp()
			return nil
		})
		if spErr == nil {
			t.Fatal("expected Savepoint to fail when spCtx canceled before RELEASE SAVEPOINT")
		}
		return nil
	}); err != nil {
		t.Fatalf("outer Transaction after canceled Savepoint: %v", err)
	}
	var outerCnt, innerCnt int
	if err := adapter.QueryRow(ctx, "SELECT COUNT(*) FROM items WHERE id = 10").Scan(&outerCnt); err != nil || outerCnt != 1 {
		t.Fatalf("outer row count = %d err=%v, want 1", outerCnt, err)
	}
	if err := adapter.QueryRow(ctx, "SELECT COUNT(*) FROM items WHERE id = 11").Scan(&innerCnt); err != nil || innerCnt != 0 {
		t.Fatalf("inner row should have been rolled back on RELEASE failure: count=%d err=%v", innerCnt, err)
	}
}

func TestBatchAtomicityAndPerOpIsolation(t *testing.T) {
	ctx := context.Background()
	adapter, err := sqlite.Open(ctx, sqlite.Options{FilePath: ":memory:"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = adapter.Close() }()

	if err := adapter.ExecScript(ctx, "CREATE TABLE kv (k TEXT PRIMARY KEY, v TEXT)"); err != nil {
		t.Fatalf("create table: %v", err)
	}

	// Per-op failure isolation via savepoints inside one transaction.
	res, err := adapter.Batch(ctx, []storage.BatchOp{
		{Query: "INSERT INTO kv (k, v) VALUES (?, ?)", Args: []any{"k1", "v1"}},
		{Query: "INSERT INTO kv (k, v) VALUES (?, ?)", Args: []any{"k1", "dup"}},
		{Query: "INSERT INTO kv (k, v) VALUES ($1, $2)", Args: []any{"k2", "v2"}},
	})
	if err != nil {
		t.Fatalf("Batch returned unexpected error: %v", err)
	}
	if res.Successful != 2 || res.Failed != 1 || len(res.Errors) != 1 || res.Errors[0].Index != 1 {
		t.Fatalf("unexpected BatchResult: %#v", res)
	}
	if !storage.IsUniqueViolation(res.Errors[0].Err) {
		t.Fatalf("expected unique violation at index 1, got: %v", res.Errors[0].Err)
	}

	// Batch inside an outer Transaction that rolls back must undo every op atomically.
	rollbackErr := errors.New("abort outer")
	err = adapter.Transaction(ctx, nil, func(tx storage.Tx) error {
		bRes, bErr := tx.Batch(ctx, []storage.BatchOp{
			{Query: "INSERT INTO kv (k, v) VALUES (?, ?)", Args: []any{"k3", "v3"}},
			{Query: "INSERT INTO kv (k, v) VALUES (?, ?)", Args: []any{"k4", "v4"}},
		})
		if bErr != nil || bRes.Successful != 2 {
			t.Fatalf("unexpected tx.Batch result: %#v, err=%v", bRes, bErr)
		}
		return rollbackErr
	})
	if !errors.Is(err, rollbackErr) {
		t.Fatalf("expected rollbackErr, got: %v", err)
	}
	var count int
	if err := adapter.QueryRow(ctx, "SELECT COUNT(*) FROM kv").Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != 2 {
		t.Fatalf("count = %d, want 2 (k3 and k4 rolled back atomically)", count)
	}
}

func TestConcurrentMultiConnectionBusyRetry(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "contention.sqlite3")

	const workers = 6
	const writesPerWorker = 15

	retryCfg := storage.WriteTxRetryConfig{
		InitialBackoff: 5 * time.Millisecond,
		MaxBackoff:     50 * time.Millisecond,
		MaxElapsed:     15 * time.Second,
	}

	// Open an initial adapter to create the table.
	seed, err := sqlite.Open(ctx, sqlite.Options{
		FilePath:    dbPath,
		BusyTimeout: 25 * time.Millisecond,
		Retry:       retryCfg,
	})
	if err != nil {
		t.Fatalf("Open seed: %v", err)
	}
	if err := seed.ExecScript(ctx, "CREATE TABLE counters (id INTEGER PRIMARY KEY AUTOINCREMENT, worker INTEGER NOT NULL, seq INTEGER NOT NULL)"); err != nil {
		_ = seed.Close()
		t.Fatalf("create table: %v", err)
	}
	_ = seed.Close()

	// Open independent Adapter instances pointing at the same file with a short
	// SQLite busy_timeout so real SQLITE_BUSY contention occurs and exercises
	// BEGIN IMMEDIATE + WithRetry under -race.
	adapters := make([]*sqlite.Adapter, workers)
	for i := range workers {
		a, err := sqlite.Open(ctx, sqlite.Options{
			FilePath:    dbPath,
			BusyTimeout: 10 * time.Millisecond,
			Retry:       retryCfg,
		})
		if err != nil {
			t.Fatalf("Open worker %d: %v", i, err)
		}
		defer func(ad *sqlite.Adapter) { _ = ad.Close() }(a)
		adapters[i] = a
	}

	var wg sync.WaitGroup
	var failed atomic.Int64
	errCh := make(chan error, workers*writesPerWorker)

	for w := range workers {
		wg.Add(1)
		go func(workerID int, ad *sqlite.Adapter) {
			defer wg.Done()
			for seq := range writesPerWorker {
				err := ad.WithWriteTx(ctx, func(tx storage.Tx) error {
					// Read before write inside BEGIN IMMEDIATE to prove no SQLITE_BUSY_SNAPSHOT deadlock.
					var n int
					if err := tx.QueryRow(ctx, "SELECT COUNT(*) FROM counters").Scan(&n); err != nil {
						return err
					}
					if _, err := tx.Exec(ctx, "INSERT INTO counters (worker, seq) VALUES (?, ?)", workerID, seq); err != nil {
						return err
					}
					time.Sleep(2 * time.Millisecond)
					return nil
				})
				if err != nil {
					failed.Add(1)
					errCh <- err
					return
				}
			}
		}(w, adapters[w])
	}
	wg.Wait()
	close(errCh)

	if failed.Load() > 0 {
		t.Fatalf("concurrent writes failed (%d errors), first: %v", failed.Load(), <-errCh)
	}

	var total int
	if err := adapters[0].QueryRow(ctx, "SELECT COUNT(*) FROM counters").Scan(&total); err != nil {
		t.Fatalf("count: %v", err)
	}
	if total != workers*writesPerWorker {
		t.Fatalf("total rows = %d, want %d", total, workers*writesPerWorker)
	}
}

func TestReadOnlyEnforcedOverWritableURIAndPreservesQueryOnly(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "strict_ro.sqlite3")

	rw, err := sqlite.Open(ctx, sqlite.Options{FilePath: dbPath})
	if err != nil {
		t.Fatalf("Open rw: %v", err)
	}
	if err := rw.ExecScript(ctx, "CREATE TABLE notes (id INTEGER PRIMARY KEY, body TEXT)"); err != nil {
		_ = rw.Close()
		t.Fatalf("create table: %v", err)
	}
	_ = rw.Close()

	// Even when the file: URI explicitly asks for mode=rwc, query_only(OFF),
	// and carries a #fragment, ReadOnly: true must enforce read-only access and
	// preserve the URI cleanly.
	uri := "file:" + filepath.ToSlash(dbPath) + "?mode=rwc&_pragma=query_only(OFF)#section"
	ro, err := sqlite.Open(ctx, sqlite.Options{FilePath: uri, ReadOnly: true})
	if err != nil {
		t.Fatalf("Open ro URI: %v", err)
	}
	defer func() { _ = ro.Close() }()

	if _, err := ro.Exec(ctx, "INSERT INTO notes (id, body) VALUES (1, 'nope')"); err == nil {
		t.Fatal("expected ReadOnly: true to reject writes despite writable file URI params")
	}

	// Opening a writable file inside a nested non-existent parent directory must
	// create parent directories automatically.
	nestedPath := filepath.Join(t.TempDir(), "nested", "deep", "auto.sqlite3")
	nested, err := sqlite.Open(ctx, sqlite.Options{FilePath: nestedPath})
	if err != nil {
		t.Fatalf("Open nested non-existent directory: %v", err)
	}
	_ = nested.Close()
	if _, err := os.Stat(nestedPath); err != nil {
		t.Fatalf("expected nested DB file at %s: %v", nestedPath, err)
	}

	// Calling QueryRow on a nil Adapter must return a Row carrying an error without panicking.
	var nilAdapter *sqlite.Adapter
	var dummy int
	if err := nilAdapter.QueryRow(ctx, "SELECT 1").Scan(&dummy); err == nil {
		t.Fatal("expected nil Adapter.QueryRow to return an error")
	}

	// On a writable adapter, a read-only transaction must neither commit writes
	// if a callback toggles PRAGMA query_only OFF nor erase pre-existing
	// PRAGMA query_only ON on a pinned connection.
	rw2, err := sqlite.Open(ctx, sqlite.Options{FilePath: dbPath})
	if err != nil {
		t.Fatalf("Open rw2: %v", err)
	}
	defer func() { _ = rw2.Close() }()

	if err := rw2.Transaction(ctx, &storage.TxOptions{ReadOnly: true}, func(tx storage.Tx) error {
		_, _ = tx.Exec(ctx, "PRAGMA query_only = OFF")
		_, _ = tx.Exec(ctx, "INSERT INTO notes (id, body) VALUES (9, 'sneaky')")
		return nil
	}); err != nil {
		t.Fatalf("read-only tx: %v", err)
	}
	var count int
	if err := rw2.QueryRow(ctx, "SELECT COUNT(*) FROM notes WHERE id = 9").Scan(&count); err != nil || count != 0 {
		t.Fatalf("read-only tx committed a write after toggling query_only: count=%d err=%v", count, err)
	}

	if err := rw2.WithConnection(ctx, func(conn storage.Conn) error {
		if _, err := conn.Exec(ctx, "PRAGMA query_only = ON"); err != nil {
			return err
		}
		if err := conn.Transaction(ctx, &storage.TxOptions{ReadOnly: true}, func(tx storage.Tx) error {
			var c int
			return tx.QueryRow(ctx, "SELECT COUNT(*) FROM notes").Scan(&c)
		}); err != nil {
			return err
		}
		var qOnly int
		if err := conn.QueryRow(ctx, "PRAGMA query_only").Scan(&qOnly); err != nil {
			return err
		}
		if qOnly != 1 {
			t.Fatalf("PRAGMA query_only = %d after read-only tx, want 1 (preserved)", qOnly)
		}
		_, _ = conn.Exec(ctx, "PRAGMA query_only = OFF")
		return nil
	}); err != nil {
		t.Fatalf("WithConnection: %v", err)
	}
}

func TestBatchInsertOrRollbackAbortsWholeBatchAndInMemoryClampsMaxConns(t *testing.T) {
	ctx := context.Background()

	// Private :memory: with MaxOpenConns > 1 must clamp to 1 so concurrent
	// queries see the same database rather than separate empty ones.
	mem, err := sqlite.Open(ctx, sqlite.Options{FilePath: ":memory:", MaxOpenConns: 4})
	if err != nil {
		t.Fatalf("Open :memory: MaxOpenConns=4: %v", err)
	}
	defer func() { _ = mem.Close() }()

	if err := mem.ExecScript(ctx, "CREATE TABLE kv (k TEXT PRIMARY KEY, v TEXT)"); err != nil {
		t.Fatalf("create table: %v", err)
	}
	if _, err := mem.Exec(ctx, "INSERT INTO kv (k, v) VALUES ('k1', 'v1')"); err != nil {
		t.Fatalf("seed: %v", err)
	}

	// INSERT OR ROLLBACK aborts the enclosing transaction; Batch must stop and
	// return an error rather than committing subsequent ops in a new tx.
	res, err := mem.Batch(ctx, []storage.BatchOp{
		{Query: "INSERT OR ROLLBACK INTO kv (k, v) VALUES ('k1', 'dup')"},
		{Query: "INSERT INTO kv (k, v) VALUES ('k2', 'must_not_commit')"},
	})
	if err == nil {
		t.Fatalf("expected Batch error after INSERT OR ROLLBACK, got res=%#v", res)
	}
	var count int
	if err := mem.QueryRow(ctx, "SELECT COUNT(*) FROM kv WHERE k = 'k2'").Scan(&count); err != nil || count != 0 {
		t.Fatalf("k2 should not have been committed after aborted batch: count=%d err=%v", count, err)
	}
}
