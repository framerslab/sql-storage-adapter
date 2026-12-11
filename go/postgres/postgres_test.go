package postgres_test

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	storage "github.com/framerslab/sql-storage-adapter/go"
	"github.com/framerslab/sql-storage-adapter/go/postgres"
)

func testURL(t *testing.T) string {
	t.Helper()
	u := os.Getenv("POSTGRES_TEST_URL")
	if u == "" {
		t.Skip("POSTGRES_TEST_URL not set")
	}
	return u
}

func uniqueIdent(prefix string) string {
	return fmt.Sprintf("%s_%x", prefix, rand.Uint64()&0xffffffff)
}

func TestPostgresPlaceholdersJSONBAndDollarQuotes(t *testing.T) {
	ctx := context.Background()
	adapter, err := postgres.Open(ctx, postgres.Options{ConnectionString: testURL(t)})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = adapter.Close() }()

	if adapter.Dialect() != storage.DialectPostgres || adapter.Kind() != "postgres" {
		t.Fatalf("unexpected dialect/kind: %q/%q", adapter.Dialect(), adapter.Kind())
	}
	if !adapter.HasCapability(storage.CapAdvisoryLocks) || !adapter.HasCapability(storage.CapListenNotify) || !adapter.HasCapability(storage.CapJSON) {
		t.Fatalf("missing expected postgres capabilities: %#v", adapter.Capabilities())
	}

	table := uniqueIdent("pg_ph")
	t.Cleanup(func() {
		_ = adapter.ExecScript(context.Background(), "DROP TABLE IF EXISTS "+table)
	})

	if err := adapter.ExecScript(ctx, fmt.Sprintf("CREATE TABLE %s (id INTEGER PRIMARY KEY, label TEXT NOT NULL UNIQUE)", table)); err != nil {
		t.Fatalf("create table: %v", err)
	}

	// ? -> $n with literal '?' preserved
	if _, err := adapter.Exec(ctx, fmt.Sprintf("INSERT INTO %s (id, label) VALUES (?, 'Why?')", table), 1); err != nil {
		t.Fatalf("insert: %v", err)
	}
	var label string
	if err := adapter.QueryRow(ctx, fmt.Sprintf("SELECT label FROM %s WHERE id = ?", table), 1).Scan(&label); err != nil {
		t.Fatalf("select: %v", err)
	}
	if label != "Why?" {
		t.Fatalf("label = %q, want Why?", label)
	}

	// Unique violation -> SQLSTATE 23505
	_, err = adapter.Exec(ctx, fmt.Sprintf("INSERT INTO %s (id, label) VALUES (?, ?)", table), 2, "Why?")
	if err == nil || !storage.IsUniqueViolation(err) {
		t.Fatalf("expected unique violation (23505), got: %v", err)
	}

	// Parameterless JSONB ? operator
	var has bool
	if err := adapter.QueryRow(ctx, `SELECT '{"a":1}'::jsonb ? 'a'`).Scan(&has); err != nil || !has {
		t.Fatalf("parameterless jsonb ?: has=%v err=%v", has, err)
	}

	// ?? escape with positional ? placeholders
	var v int
	if err := adapter.QueryRow(ctx, `SELECT ?::jsonb ?? 'a', ?::int`, `{"a":1}`, 4).Scan(&has, &v); err != nil || !has || v != 4 {
		t.Fatalf("jsonb ?? escape: has=%v v=%d err=%v", has, v, err)
	}

	// ?| and ?& operators alongside ?|| concatenation
	var anyKey, allKeys bool
	var concat string
	if err := adapter.QueryRow(
		ctx,
		`SELECT ?::jsonb ?| array['a','z'], ?::jsonb ?& array['a','b'], ?||'x'::text`,
		`{"a":1}`, `{"a":1,"b":2}`, "a",
	).Scan(&anyKey, &allKeys, &concat); err != nil || !anyKey || !allKeys || concat != "ax" {
		t.Fatalf("jsonb ?|/?&/?||: any=%v all=%v concat=%q err=%v", anyKey, allKeys, concat, err)
	}

	// Dollar-quoted PL/pgSQL in ExecScript
	fnName := uniqueIdent("pg_fn")
	t.Cleanup(func() {
		_ = adapter.ExecScript(context.Background(), fmt.Sprintf("DROP FUNCTION IF EXISTS %s(INTEGER)", fnName))
	})
	script := fmt.Sprintf(`
		CREATE FUNCTION %s(x INTEGER) RETURNS INTEGER AS $body$
		DECLARE
			res INTEGER;
		BEGIN
			res := x * 2;
			RETURN res;
		END;
		$body$ LANGUAGE plpgsql;
		-- trailing comment; should not fail
	`, fnName)
	if err := adapter.ExecScript(ctx, script); err != nil {
		t.Fatalf("ExecScript with PL/pgSQL: %v", err)
	}
	var doubled int
	if err := adapter.QueryRow(ctx, fmt.Sprintf("SELECT %s(?)", fnName), 21).Scan(&doubled); err != nil || doubled != 42 {
		t.Fatalf("PL/pgSQL call: doubled=%d err=%v", doubled, err)
	}
}

func TestPostgresSegmentIsolation(t *testing.T) {
	ctx := context.Background()
	u := testURL(t)
	segA := uniqueIdent("seg_a")
	segB := uniqueIdent("seg_b")

	a, err := postgres.Open(ctx, postgres.Options{ConnectionString: u, Segment: segA})
	if err != nil {
		t.Fatalf("Open segA: %v", err)
	}
	defer func() {
		_ = a.ExecScript(context.Background(), "DROP SCHEMA IF EXISTS "+segA+" CASCADE")
		_ = a.Close()
	}()

	b, err := postgres.Open(ctx, postgres.Options{ConnectionString: u, Segment: segB})
	if err != nil {
		t.Fatalf("Open segB: %v", err)
	}
	defer func() {
		_ = b.ExecScript(context.Background(), "DROP SCHEMA IF EXISTS "+segB+" CASCADE")
		_ = b.Close()
	}()

	if err := a.ExecScript(ctx, "CREATE TABLE items (id INTEGER PRIMARY KEY, label TEXT NOT NULL)"); err != nil {
		t.Fatalf("create in segA: %v", err)
	}
	if err := b.ExecScript(ctx, "CREATE TABLE items (id INTEGER PRIMARY KEY, label TEXT NOT NULL)"); err != nil {
		t.Fatalf("create in segB: %v", err)
	}
	if _, err := a.Exec(ctx, "INSERT INTO items (id, label) VALUES (?, ?)", 1, "from_a"); err != nil {
		t.Fatalf("insert in segA: %v", err)
	}
	if _, err := b.Exec(ctx, "INSERT INTO items (id, label) VALUES (?, ?)", 1, "from_b"); err != nil {
		t.Fatalf("insert in segB: %v", err)
	}

	var gotA, gotB string
	if err := a.QueryRow(ctx, "SELECT label FROM items WHERE id = 1").Scan(&gotA); err != nil {
		t.Fatalf("select segA: %v", err)
	}
	if err := b.QueryRow(ctx, "SELECT label FROM items WHERE id = 1").Scan(&gotB); err != nil {
		t.Fatalf("select segB: %v", err)
	}
	if gotA != "from_a" || gotB != "from_b" {
		t.Fatalf("segment bleed: segA=%q segB=%q", gotA, gotB)
	}
}

func TestPostgresReadOnlySavepointBatchAndAdvisoryLock(t *testing.T) {
	ctx := context.Background()
	adapter, err := postgres.Open(ctx, postgres.Options{ConnectionString: testURL(t)})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = adapter.Close() }()

	table := uniqueIdent("pg_tx")
	t.Cleanup(func() {
		_ = adapter.ExecScript(context.Background(), "DROP TABLE IF EXISTS "+table)
	})
	if err := adapter.ExecScript(ctx, fmt.Sprintf("CREATE TABLE %s (id INTEGER PRIMARY KEY, val TEXT NOT NULL)", table)); err != nil {
		t.Fatalf("create table: %v", err)
	}

	// Read-only transaction refuses writes.
	err = adapter.Transaction(ctx, &storage.TxOptions{ReadOnly: true}, func(tx storage.Tx) error {
		_, wErr := tx.Exec(ctx, fmt.Sprintf("INSERT INTO %s (id, val) VALUES (1, 'no')", table))
		return wErr
	})
	if err == nil {
		t.Fatal("expected write in read-only tx to fail")
	}

	// Savepoint keeps outer work when inner fails.
	err = adapter.Transaction(ctx, nil, func(tx storage.Tx) error {
		if _, err := tx.Exec(ctx, fmt.Sprintf("INSERT INTO %s (id, val) VALUES (1, 'kept')", table)); err != nil {
			return err
		}
		_ = tx.Savepoint(ctx, "sp_inner", func(tx storage.Tx) error {
			if _, err := tx.Exec(ctx, fmt.Sprintf("INSERT INTO %s (id, val) VALUES (2, 'dropped')", table)); err != nil {
				return err
			}
			return errors.New("abort inner")
		})
		return nil
	})
	if err != nil {
		t.Fatalf("Transaction with savepoint: %v", err)
	}

	// If Savepoint's context cancels right before RELEASE SAVEPOINT, Savepoint
	// must roll back its writes and leave the outer tx healthy.
	if err := adapter.Transaction(ctx, nil, func(tx storage.Tx) error {
		if _, err := tx.Exec(ctx, fmt.Sprintf("INSERT INTO %s (id, val) VALUES (10, 'outer')", table)); err != nil {
			return err
		}
		spCtx, cancelSp := context.WithCancel(ctx)
		defer cancelSp()
		spErr := tx.Savepoint(spCtx, "sp_cancel", func(spTx storage.Tx) error {
			if _, err := spTx.Exec(spCtx, fmt.Sprintf("INSERT INTO %s (id, val) VALUES (11, 'inner')", table)); err != nil {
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
	if err := adapter.QueryRow(ctx, fmt.Sprintf("SELECT COUNT(*) FROM %s WHERE id = 10", table)).Scan(&outerCnt); err != nil || outerCnt != 1 {
		t.Fatalf("outer row count = %d err=%v, want 1", outerCnt, err)
	}
	if err := adapter.QueryRow(ctx, fmt.Sprintf("SELECT COUNT(*) FROM %s WHERE id = 11", table)).Scan(&innerCnt); err != nil || innerCnt != 0 {
		t.Fatalf("inner row should have been rolled back on RELEASE failure: count=%d err=%v", innerCnt, err)
	}
	if _, err := adapter.Exec(ctx, fmt.Sprintf("DELETE FROM %s WHERE id = 10", table)); err != nil {
		t.Fatalf("cleanup row 10: %v", err)
	}

	// Batch isolates a failing unique violation via savepoint while committing valid ops.
	bRes, err := adapter.Batch(ctx, []storage.BatchOp{
		{Query: fmt.Sprintf("INSERT INTO %s (id, val) VALUES (?, ?)", table), Args: []any{1, "dup"}},
		{Query: fmt.Sprintf("INSERT INTO %s (id, val) VALUES (?, ?)", table), Args: []any{2, "ok2"}},
		{Query: fmt.Sprintf("INSERT INTO %s (id, val) VALUES (?, ?)", table), Args: []any{3, "ok3"}},
	})
	if err != nil {
		t.Fatalf("Batch: %v", err)
	}
	if bRes.Successful != 2 || bRes.Failed != 1 || len(bRes.Errors) != 1 || bRes.Errors[0].Index != 0 || !storage.IsUniqueViolation(bRes.Errors[0].Err) {
		t.Fatalf("unexpected BatchResult: %#v", bRes)
	}

	var count int
	if err := adapter.QueryRow(ctx, fmt.Sprintf("SELECT COUNT(*) FROM %s", table)).Scan(&count); err != nil || count != 3 {
		t.Fatalf("count=%d err=%v, want 3", count, err)
	}

	// WithConnection pins one session for pg_advisory_lock / pg_advisory_unlock.
	lockKey := int64(918273645)
	err = adapter.WithConnection(ctx, func(conn storage.Conn) error {
		var locked bool
		if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", lockKey).Scan(&locked); err != nil {
			return err
		}
		if !locked {
			return errors.New("expected to acquire session advisory lock")
		}
		var unlocked bool
		if err := conn.QueryRow(ctx, "SELECT pg_advisory_unlock($1)", lockKey).Scan(&unlocked); err != nil {
			return err
		}
		if !unlocked {
			return errors.New("expected pg_advisory_unlock on same pinned session to return true")
		}
		return nil
	})
	if err != nil {
		t.Fatalf("WithConnection advisory lock: %v", err)
	}
}

func TestPostgresListenNotify(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	adapter, err := postgres.Open(ctx, postgres.Options{ConnectionString: testURL(t)})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = adapter.Close() }()

	// Reject invalid channel names.
	if _, err := adapter.Listen(ctx, "bad; DROP TABLE x", func(string) {}); err == nil {
		t.Fatal("expected Listen to reject invalid channel name")
	}
	if err := adapter.Notify(ctx, "bad channel", "x"); err == nil {
		t.Fatal("expected Notify to reject invalid channel name")
	}

	channel := uniqueIdent("pg_chan")
	received := make(chan string, 4)

	stop, err := adapter.Listen(ctx, channel, func(payload string) {
		received <- payload
	})
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer func() { _ = stop() }()

	if err := adapter.Notify(ctx, channel, "hello-world"); err != nil {
		t.Fatalf("Notify: %v", err)
	}

	select {
	case got := <-received:
		if got != "hello-world" {
			t.Fatalf("payload = %q, want hello-world", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for PostgreSQL notification")
	}

	if err := stop(); err != nil {
		t.Fatalf("stop: %v", err)
	}
}

func TestPostgresExistingDBOwnership(t *testing.T) {
	ctx := context.Background()
	primary, err := postgres.Open(ctx, postgres.Options{ConnectionString: testURL(t)})
	if err != nil {
		t.Fatalf("Open primary: %v", err)
	}
	defer func() { _ = primary.Close() }()

	// Segment cannot be combined with ExistingDB.
	if _, err := postgres.Open(ctx, postgres.Options{ExistingDB: primary.DB(), Segment: "bad"}); err == nil {
		t.Fatal("expected error combining ExistingDB with Segment")
	}

	wrapped, err := postgres.Open(ctx, postgres.Options{ExistingDB: primary.DB()})
	if err != nil {
		t.Fatalf("Open ExistingDB: %v", err)
	}
	if wrapped.Pool() != nil {
		t.Fatal("expected nil Pool() when opened with ExistingDB")
	}
	if err := wrapped.Ping(ctx); err != nil {
		t.Fatalf("wrapped Ping: %v", err)
	}
	if err := wrapped.Close(); err != nil {
		t.Fatalf("wrapped Close: %v", err)
	}

	// Closing the wrapped adapter must NOT close the caller's DB, and the closed
	// wrapper must reject further queries.
	if err := primary.Ping(ctx); err != nil {
		t.Fatalf("primary DB closed unexpectedly after wrapped.Close(): %v", err)
	}
	if err := wrapped.Ping(ctx); err == nil {
		t.Fatal("expected closed ExistingDB wrapper to reject Ping")
	}
	var one int
	if err := wrapped.QueryRow(ctx, "SELECT 1").Scan(&one); err == nil {
		t.Fatal("expected closed ExistingDB wrapper to reject QueryRow")
	}

	// Nil adapter QueryRow returns error without panicking.
	var nilAdapter *postgres.Adapter
	if err := nilAdapter.QueryRow(ctx, "SELECT 1").Scan(&one); err == nil {
		t.Fatal("expected nil Adapter.QueryRow to return an error")
	}

	// Multi-statement ExecScript runs on one pinned session so TEMP tables persist across statements.
	tempScript := "CREATE TEMP TABLE pg_script_tmp (id INTEGER); INSERT INTO pg_script_tmp (id) VALUES (1); DROP TABLE pg_script_tmp;"
	if err := primary.ExecScript(ctx, tempScript); err != nil {
		t.Fatalf("ExecScript with TEMP table across statements failed: %v", err)
	}
}

func TestPostgresReservedKeywordAndParallelSegmentOpen(t *testing.T) {
	ctx := context.Background()
	u := testURL(t)

	// Reject Segment combined with connection string carrying startup options=.
	sep := "?"
	for i := 0; i < len(u); i++ {
		if u[i] == '?' {
			sep = "&"
			break
		}
	}
	if _, err := postgres.Open(ctx, postgres.Options{
		ConnectionString: u + sep + "options=-csearch_path=public",
		Segment:          "app",
	}); err == nil {
		t.Fatal("expected Open to reject Segment combined with options= startup parameter")
	}

	// Reserved SQL keyword accepted by ValidateSegment must open cleanly.
	kw, err := postgres.Open(ctx, postgres.Options{ConnectionString: u, Segment: "select"})
	if err != nil {
		t.Fatalf("Open reserved-keyword segment: %v", err)
	}
	t.Cleanup(func() {
		_ = kw.ExecScript(context.Background(), `DROP SCHEMA IF EXISTS "select" CASCADE`)
		_ = kw.Close()
	})
	var cur string
	if err := kw.QueryRow(ctx, "SELECT current_schema()").Scan(&cur); err != nil || cur != "select" {
		t.Fatalf("current_schema = %q err=%v, want select", cur, err)
	}

	// Parallel first opens against the same missing segment must all succeed.
	seg := uniqueIdent("seg_race")
	const parallel = 6
	var wg sync.WaitGroup
	errs := make(chan error, parallel)
	adapters := make([]*postgres.Adapter, parallel)
	for i := range parallel {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ad, openErr := postgres.Open(ctx, postgres.Options{ConnectionString: u, Segment: seg})
			if openErr != nil {
				errs <- openErr
				return
			}
			adapters[idx] = ad
		}(i)
	}
	wg.Wait()
	close(errs)

	t.Cleanup(func() {
		for _, ad := range adapters {
			if ad != nil {
				_ = ad.ExecScript(context.Background(), fmt.Sprintf(`DROP SCHEMA IF EXISTS "%s" CASCADE`, seg))
				_ = ad.Close()
			}
		}
	})

	for openErr := range errs {
		t.Fatalf("concurrent Open on missing segment failed: %v", openErr)
	}
}

func TestPostgresListenHandlerPanicRecoveryAndSelfStop(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	adapter, err := postgres.Open(ctx, postgres.Options{ConnectionString: testURL(t)})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = adapter.Close() }()

	channel := uniqueIdent("pg_safe_chan")
	var calls atomic.Int32
	stopped := make(chan struct{})
	var stopFn func() error
	var stopMu sync.Mutex

	stop, err := adapter.Listen(ctx, channel, func(payload string) {
		n := calls.Add(1)
		if n == 1 {
			panic("simulated handler panic")
		}
		// Calling stop() from inside the handler must not deadlock.
		stopMu.Lock()
		fn := stopFn
		stopMu.Unlock()
		if fn != nil {
			_ = fn()
		}
		close(stopped)
	})
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	stopMu.Lock()
	stopFn = stop
	stopMu.Unlock()
	defer func() { _ = stop() }()

	if err := adapter.Notify(ctx, channel, "first-panics"); err != nil {
		t.Fatalf("Notify 1: %v", err)
	}
	if err := adapter.Notify(ctx, channel, "second-stops"); err != nil {
		t.Fatalf("Notify 2: %v", err)
	}

	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for second notification or self-stop deadlocked")
	}

	if err := stop(); err == nil {
		t.Fatal("expected stop() to report recovered handler panic error")
	}
}
