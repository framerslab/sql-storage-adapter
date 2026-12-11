package migrations_test

import (
	"context"
	"database/sql"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"testing/fstest"

	storage "github.com/framerslab/sql-storage-adapter/go"
	"github.com/framerslab/sql-storage-adapter/go/migrations"
	"github.com/framerslab/sql-storage-adapter/go/postgres"
	"github.com/framerslab/sql-storage-adapter/go/sqlite"
)

func uniqueIdent(prefix string) string {
	return fmt.Sprintf("%s_%x", prefix, rand.Uint64()&0xffffffff)
}

func TestReadFSAndReadDir(t *testing.T) {
	t.Run("orders NNN_ and NNNN_ files numerically and skips non-sql files", func(t *testing.T) {
		fsys := fstest.MapFS{
			"010_c.sql":  {Data: []byte("SELECT 3;")},
			"002_b.sql":  {Data: []byte("SELECT 2;")},
			"0001_a.sql": {Data: []byte("SELECT 1;")},
			"README.md":  {Data: []byte("# docs")},
		}
		list, err := migrations.ReadFS(fsys, ".", migrations.ReadOptions{})
		if err != nil {
			t.Fatalf("ReadFS: %v", err)
		}
		got := []string{list[0].Name, list[1].Name, list[2].Name}
		want := []string{"0001_a.sql", "002_b.sql", "010_c.sql"}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("names = %v, want %v", got, want)
		}
	})

	t.Run("dialect subfolder fallback", func(t *testing.T) {
		fsys := fstest.MapFS{
			"sql/001_shared.sql":      {Data: []byte("SELECT 1;")},
			"sql/postgres/001_pg.sql": {Data: []byte("SELECT 2;")},
		}
		pgList, err := migrations.ReadFS(fsys, "sql", migrations.ReadOptions{Dialect: storage.DialectPostgres})
		if err != nil {
			t.Fatalf("ReadFS postgres: %v", err)
		}
		if len(pgList) != 1 || pgList[0].Name != "001_pg.sql" {
			t.Fatalf("pgList = %#v, want [001_pg.sql]", pgList)
		}

		sqList, err := migrations.ReadFS(fsys, "sql", migrations.ReadOptions{Dialect: storage.DialectSQLite})
		if err != nil {
			t.Fatalf("ReadFS sqlite: %v", err)
		}
		if len(sqList) != 1 || sqList[0].Name != "001_shared.sql" {
			t.Fatalf("sqList = %#v, want [001_shared.sql]", sqList)
		}

		// Backslash directory paths are normalized cleanly for fs.FS.
		winList, err := migrations.ReadFS(fsys, `sql\postgres`, migrations.ReadOptions{})
		if err != nil || len(winList) != 1 || winList[0].Name != "001_pg.sql" {
			t.Fatalf("ReadFS backslash dir = %#v, err=%v", winList, err)
		}
	})

	t.Run("rejects bad filenames and duplicate numbers", func(t *testing.T) {
		badName := fstest.MapFS{"001-bad name.sql": {Data: []byte("SELECT 1;")}}
		if _, err := migrations.ReadFS(badName, ".", migrations.ReadOptions{}); err == nil || !strings.Contains(err.Error(), "001-bad name.sql") {
			t.Fatalf("expected bad filename error, got: %v", err)
		}

		dupNum := fstest.MapFS{
			"001_a.sql":  {Data: []byte("SELECT 1;")},
			"0001_b.sql": {Data: []byte("SELECT 2;")},
		}
		if _, err := migrations.ReadFS(dupNum, ".", migrations.ReadOptions{}); err == nil || !strings.Contains(err.Error(), "used twice") {
			t.Fatalf("expected duplicate number error, got: %v", err)
		}
	})

	t.Run("ReadDir from filesystem", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "002_two.sql"), []byte("SELECT 2;"), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
		if err := os.WriteFile(filepath.Join(dir, "001_one.sql"), []byte("SELECT 1;"), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
		list, err := migrations.ReadDir(dir, migrations.ReadOptions{})
		if err != nil {
			t.Fatalf("ReadDir: %v", err)
		}
		if len(list) != 2 || list[0].Name != "001_one.sql" || list[1].Name != "002_two.sql" {
			t.Fatalf("ReadDir = %#v", list)
		}
	})
}

func runAdapterMigrationSuite(t *testing.T, openAdapter func(t *testing.T) storage.Adapter) {
	t.Helper()
	ctx := context.Background()
	db := openAdapter(t)

	suffix := uniqueIdent("m")
	ledger := "ledger_" + suffix
	notes := "notes_" + suffix
	tags := "tags_" + suffix
	more := "more_" + suffix
	outsideLedger := "ledger_out_" + suffix
	viewName := "view_" + suffix

	t.Cleanup(func() {
		_ = db.ExecScript(context.Background(), fmt.Sprintf(`
			DROP VIEW IF EXISTS %s;
			DROP TABLE IF EXISTS %s;
			DROP TABLE IF EXISTS %s;
			DROP TABLE IF EXISTS %s;
			DROP TABLE IF EXISTS %s;
			DROP TABLE IF EXISTS %s;
		`, viewName, notes, tags, more, ledger, outsideLedger))
		_ = db.Close()
	})

	list := []migrations.Migration{
		{Name: "001_notes.sql", SQL: fmt.Sprintf("CREATE TABLE %s (id INTEGER PRIMARY KEY, body TEXT NOT NULL);", notes)},
		{
			Name: "002_tags.sql",
			SQL: fmt.Sprintf("-- comment; with semicolon\nCREATE TABLE %s (id INTEGER PRIMARY KEY, label TEXT NOT NULL);\nINSERT INTO %s (id, label) VALUES (1, 'first; semi');", tags, tags),
		},
	}

	// Idempotent Run
	first, err := migrations.Run(ctx, db, list, migrations.Options{Table: ledger})
	if err != nil {
		t.Fatalf("Run first: %v", err)
	}
	if !reflect.DeepEqual(first.Applied, []string{"001_notes.sql", "002_tags.sql"}) {
		t.Fatalf("first.Applied = %v", first.Applied)
	}

	second, err := migrations.Run(ctx, db, list, migrations.Options{Table: ledger})
	if err != nil {
		t.Fatalf("Run second: %v", err)
	}
	if len(second.Applied) != 0 || !reflect.DeepEqual(second.Skipped, []string{"001_notes.sql", "002_tags.sql"}) {
		t.Fatalf("second = %#v", second)
	}

	// Verify exact SHA-256 checksum recorded in ledger
	var recorded string
	if err := db.QueryRow(ctx, fmt.Sprintf("SELECT checksum FROM %s WHERE name = ?", ledger), "001_notes.sql").Scan(&recorded); err != nil {
		t.Fatalf("query ledger checksum: %v", err)
	}
	if recorded != migrations.SHA256Hex(list[0].SQL) {
		t.Fatalf("checksum = %q, want %q", recorded, migrations.SHA256Hex(list[0].SQL))
	}

	// Status check reports changed, pending, unknown without applying anything
	status, err := migrations.Status(ctx, db, []migrations.Migration{
		{Name: list[0].Name, SQL: list[0].SQL + "\n-- edited"},
		{Name: "003_more.sql", SQL: fmt.Sprintf("CREATE TABLE %s (id INTEGER PRIMARY KEY);", more)},
	}, migrations.Options{Table: ledger})
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if !reflect.DeepEqual(status.Changed, []string{"001_notes.sql"}) ||
		!reflect.DeepEqual(status.Pending, []string{"003_more.sql"}) ||
		!reflect.DeepEqual(status.Unknown, []string{"002_tags.sql"}) ||
		len(status.Applied) != 0 {
		t.Fatalf("unexpected Status: %#v", status)
	}

	// Refuses modified checksum and unknown rows before applying anything
	m3 := migrations.Migration{Name: "003_more.sql", SQL: fmt.Sprintf("CREATE TABLE %s (id INTEGER PRIMARY KEY);", more)}
	if _, err := migrations.Run(ctx, db, []migrations.Migration{
		{Name: list[0].Name, SQL: list[0].SQL + " -- edited"},
		list[1],
		m3,
	}, migrations.Options{Table: ledger}); err == nil || !strings.Contains(err.Error(), "001_notes.sql") {
		t.Fatalf("expected changed checksum refusal, got: %v", err)
	}

	if _, err := migrations.Run(ctx, db, []migrations.Migration{list[0], m3}, migrations.Options{Table: ledger}); err == nil || !strings.Contains(err.Error(), "002_tags.sql") {
		t.Fatalf("expected unknown row refusal, got: %v", err)
	}
	existsMore, err := migrations.TableOrViewExists(ctx, db, more)
	if err != nil || existsMore {
		t.Fatalf("table %s should not exist after refused run (exists=%v, err=%v)", more, existsMore, err)
	}

	// UnknownIgnore allows applying pending migration
	ignored, err := migrations.Run(ctx, db, []migrations.Migration{list[0], m3}, migrations.Options{
		Table:         ledger,
		UnknownPolicy: migrations.UnknownIgnore,
	})
	if err != nil {
		t.Fatalf("Run with UnknownIgnore: %v", err)
	}
	if !reflect.DeepEqual(ignored.Applied, []string{"003_more.sql"}) {
		t.Fatalf("ignored.Applied = %v", ignored.Applied)
	}

	// Failing migration rolls back atomically and names the migration in error
	failing := migrations.Migration{
		Name: "004_broken.sql",
		SQL:  fmt.Sprintf("INSERT INTO %s (id, body) VALUES (7, 'rollback me');\nINSERT INTO nonexistent_%s VALUES (1);", notes, suffix),
	}
	if _, err := migrations.Run(ctx, db, []migrations.Migration{list[0], list[1], m3, failing}, migrations.Options{Table: ledger}); err == nil || !strings.Contains(err.Error(), "004_broken.sql") {
		t.Fatalf("expected failing migration error naming 004_broken.sql, got: %v", err)
	}
	var rolledBackCount int
	if err := db.QueryRow(ctx, fmt.Sprintf("SELECT COUNT(*) FROM %s WHERE id = 7", notes)).Scan(&rolledBackCount); err != nil || rolledBackCount != 0 {
		t.Fatalf("failing migration was not rolled back: count=%d err=%v", rolledBackCount, err)
	}

	// Unmarked migration with top-level COMMIT must be rejected before running any SQL.
	txCtrl := migrations.Migration{
		Name: "005_tx_ctrl.sql",
		SQL:  fmt.Sprintf("INSERT INTO %s (id, body) VALUES (8, 'must_not_run');\nCOMMIT;", notes),
	}
	if _, err := migrations.Run(ctx, db, []migrations.Migration{list[0], list[1], m3, txCtrl}, migrations.Options{Table: ledger}); err == nil || !strings.Contains(err.Error(), "transaction control") {
		t.Fatalf("expected unmarked COMMIT migration to be rejected, got: %v", err)
	}
	if err := db.QueryRow(ctx, fmt.Sprintf("SELECT COUNT(*) FROM %s WHERE id = 8", notes)).Scan(&rolledBackCount); err != nil || rolledBackCount != 0 {
		t.Fatalf("rejected COMMIT migration should not have executed: count=%d err=%v", rolledBackCount, err)
	}

	// Outside-transaction marker (-- outside transaction)
	outsideSQL := "-- outside transaction\nVACUUM;"
	if db.Dialect() == storage.DialectPostgres {
		outsideSQL = fmt.Sprintf("-- outside transaction\nCREATE INDEX CONCURRENTLY IF NOT EXISTS %s_body_idx ON %s (body);", notes, notes)
	}
	outRep, err := migrations.Run(ctx, db, []migrations.Migration{{Name: "001_outside.sql", SQL: outsideSQL}}, migrations.Options{
		Table:       outsideLedger,
		LockKeyText: "outside_" + suffix,
	})
	if err != nil {
		t.Fatalf("Run outside transaction: %v", err)
	}
	if !reflect.DeepEqual(outRep.Applied, []string{"001_outside.sql"}) {
		t.Fatalf("outRep.Applied = %v", outRep.Applied)
	}

	// EnsureColumnExists adds column once and is idempotent
	added1, err := migrations.EnsureColumnExists(ctx, db, notes, "archived_at", "TEXT NOT NULL DEFAULT 'none'")
	if err != nil || !added1 {
		t.Fatalf("EnsureColumnExists first: added=%v err=%v", added1, err)
	}
	added2, err := migrations.EnsureColumnExists(ctx, db, notes, "archived_at", "TEXT NOT NULL DEFAULT 'none'")
	if err != nil || added2 {
		t.Fatalf("EnsureColumnExists second: added=%v err=%v", added2, err)
	}
	if _, err := migrations.EnsureColumnExists(ctx, db, notes+"; DROP TABLE x", "c", "TEXT"); err == nil {
		t.Fatal("expected EnsureColumnExists to reject invalid table identifier")
	}

	// Concurrent EnsureColumnExists must return true for exactly one caller and zero errors.
	const colWorkers = 4
	var colWg sync.WaitGroup
	addedCh := make(chan bool, colWorkers)
	colErrCh := make(chan error, colWorkers)
	for range colWorkers {
		colWg.Add(1)
		go func() {
			defer colWg.Done()
			added, cErr := migrations.EnsureColumnExists(ctx, db, notes, "concurrent_col", "TEXT NOT NULL DEFAULT ''")
			if cErr != nil {
				colErrCh <- cErr
				return
			}
			addedCh <- added
		}()
	}
	colWg.Wait()
	close(addedCh)
	close(colErrCh)
	for cErr := range colErrCh {
		t.Fatalf("concurrent EnsureColumnExists failed: %v", cErr)
	}
	addedCount := 0
	for a := range addedCh {
		if a {
			addedCount++
		}
	}
	if addedCount != 1 {
		t.Fatalf("concurrent EnsureColumnExists returned true %d times, want 1", addedCount)
	}

	// TableOrViewExists for table, view, and missing table
	if ok, err := migrations.TableOrViewExists(ctx, db, notes); err != nil || !ok {
		t.Fatalf("TableOrViewExists(%s): ok=%v err=%v", notes, ok, err)
	}
	if err := db.ExecScript(ctx, fmt.Sprintf("CREATE VIEW %s AS SELECT id FROM %s", viewName, notes)); err != nil {
		t.Fatalf("create view: %v", err)
	}
	if ok, err := migrations.TableOrViewExists(ctx, db, viewName); err != nil || !ok {
		t.Fatalf("TableOrViewExists(view %s): ok=%v err=%v", viewName, ok, err)
	}
	if ok, err := migrations.TableOrViewExists(ctx, db, "definitely_missing_"+suffix); err != nil || ok {
		t.Fatalf("TableOrViewExists(missing): ok=%v err=%v", ok, err)
	}

	// EnsureColumnExists and TableOrViewExists work on storage.Tx (storage.Executor).
	if err := db.Transaction(ctx, nil, func(tx storage.Tx) error {
		ok, err := migrations.TableOrViewExists(ctx, tx, notes)
		if err != nil || !ok {
			return fmt.Errorf("TableOrViewExists in tx: ok=%v err=%v", ok, err)
		}
		added, err := migrations.EnsureColumnExists(ctx, tx, notes, "in_tx_col", "TEXT NOT NULL DEFAULT ''")
		if err != nil || !added {
			return fmt.Errorf("EnsureColumnExists in tx: added=%v err=%v", added, err)
		}
		return nil
	}); err != nil {
		t.Fatalf("helpers inside tx: %v", err)
	}

	// PostgreSQL rejects >63-byte column identifiers before querying information_schema.
	if db.Dialect() == storage.DialectPostgres {
		longCol := strings.Repeat("a", 64)
		if _, err := migrations.EnsureColumnExists(ctx, db, notes, longCol, "TEXT"); err == nil {
			t.Fatal("expected EnsureColumnExists to reject 64-byte Postgres column name")
		}
		// Explicit LockKey: Int64(0) runs cleanly on PostgreSQL.
		zeroLedger := "ledger_zero_" + suffix
		t.Cleanup(func() {
			_ = db.ExecScript(context.Background(), "DROP TABLE IF EXISTS "+zeroLedger)
		})
		zeroRep, err := migrations.Run(ctx, db, []migrations.Migration{{Name: "001_zero.sql", SQL: "SELECT 1;"}}, migrations.Options{
			Table:   zeroLedger,
			LockKey: migrations.Int64(0),
		})
		if err != nil || !reflect.DeepEqual(zeroRep.Applied, []string{"001_zero.sql"}) {
			t.Fatalf("Run with LockKey=Int64(0): rep=%#v err=%v", zeroRep, err)
		}

		// EnsureColumnExists inside a REPEATABLE READ Postgres Tx encountering a
		// concurrent 42701 duplicate_column must roll back only its savepoint and
		// leave the caller's surrounding transaction healthy (no 25P02).
		if err := db.Transaction(ctx, &storage.TxOptions{Isolation: sql.LevelRepeatableRead}, func(tx storage.Tx) error {
			var one int
			if err := tx.QueryRow(ctx, "SELECT 1").Scan(&one); err != nil {
				return err
			}
			// Add column on another connection after tx's REPEATABLE READ snapshot.
			if _, err := db.Exec(ctx, fmt.Sprintf("ALTER TABLE %s ADD COLUMN race_in_tx_col TEXT NOT NULL DEFAULT ''", notes)); err != nil {
				return err
			}
			added, err := migrations.EnsureColumnExists(ctx, tx, notes, "race_in_tx_col", "TEXT NOT NULL DEFAULT ''")
			if err != nil {
				return fmt.Errorf("EnsureColumnExists on 42701 race in tx: %w", err)
			}
			if added {
				return fmt.Errorf("expected added=false when column was added concurrently")
			}
			// Subsequent query in the same tx must succeed (not 25P02 aborted).
			var cnt int
			if err := tx.QueryRow(ctx, fmt.Sprintf("SELECT COUNT(*) FROM %s", notes)).Scan(&cnt); err != nil {
				return fmt.Errorf("tx aborted after 42701 race: %w", err)
			}
			return nil
		}); err != nil {
			t.Fatalf("Postgres tx EnsureColumnExists 42701 savepoint guard: %v", err)
		}
	}

	// SQLite: BEFORE INSERT RAISE(IGNORE) suppressing ledger row insert must fail Run and roll back.
	if db.Dialect() == storage.DialectSQLite {
		trigLedger := "ledger_trig_" + suffix
		trigTable := "trig_tbl_" + suffix
		if _, err := migrations.Status(ctx, db, nil, migrations.Options{Table: trigLedger}); err != nil {
			t.Fatalf("init trig ledger: %v", err)
		}
		if err := db.ExecScript(ctx, fmt.Sprintf(`
			CREATE TRIGGER suppress_%s BEFORE INSERT ON %s
			WHEN NEW.name = '001_suppressed.sql'
			BEGIN SELECT RAISE(IGNORE); END;
		`, suffix, trigLedger)); err != nil {
			t.Fatalf("create trigger: %v", err)
		}
		_, err := migrations.Run(ctx, db, []migrations.Migration{
			{Name: "001_suppressed.sql", SQL: fmt.Sprintf("CREATE TABLE %s (id INTEGER PRIMARY KEY);", trigTable)},
		}, migrations.Options{Table: trigLedger})
		if err == nil || !strings.Contains(err.Error(), "affected 0 rows") {
			t.Fatalf("expected ledger insert 0 rows error, got: %v", err)
		}
		if ok, err := migrations.TableOrViewExists(ctx, db, trigTable); err != nil || ok {
			t.Fatalf("suppressed migration should have rolled back %s: ok=%v err=%v", trigTable, ok, err)
		}
	}
}

func TestMigrationsSQLite(t *testing.T) {
	runAdapterMigrationSuite(t, func(t *testing.T) storage.Adapter {
		db, err := sqlite.Open(context.Background(), sqlite.Options{
			FilePath: filepath.Join(t.TempDir(), "mig.sqlite3"),
		})
		if err != nil {
			t.Fatalf("sqlite.Open: %v", err)
		}
		return db
	})
}

func TestMigrationsPostgres(t *testing.T) {
	u := os.Getenv("POSTGRES_TEST_URL")
	if u == "" {
		t.Skip("POSTGRES_TEST_URL not set")
	}
	runAdapterMigrationSuite(t, func(t *testing.T) storage.Adapter {
		db, err := postgres.Open(context.Background(), postgres.Options{ConnectionString: u})
		if err != nil {
			t.Fatalf("postgres.Open: %v", err)
		}
		return db
	})
}

func TestMigrationsPostgresConcurrentAdvisoryLockRace(t *testing.T) {
	u := os.Getenv("POSTGRES_TEST_URL")
	if u == "" {
		t.Skip("POSTGRES_TEST_URL not set")
	}
	ctx := context.Background()
	suffix := uniqueIdent("race")
	ledger := "race_ledger_" + suffix
	tblA := "race_a_" + suffix
	tblB := "race_b_" + suffix

	a, err := postgres.Open(ctx, postgres.Options{ConnectionString: u})
	if err != nil {
		t.Fatalf("Open a: %v", err)
	}
	defer func() {
		_ = a.ExecScript(context.Background(), fmt.Sprintf("DROP TABLE IF EXISTS %s; DROP TABLE IF EXISTS %s; DROP TABLE IF EXISTS %s;", tblA, tblB, ledger))
		_ = a.Close()
	}()
	b, err := postgres.Open(ctx, postgres.Options{ConnectionString: u})
	if err != nil {
		t.Fatalf("Open b: %v", err)
	}
	defer func() { _ = b.Close() }()

	list := []migrations.Migration{
		{Name: "001_a.sql", SQL: fmt.Sprintf("CREATE TABLE %s (id INTEGER PRIMARY KEY); SELECT pg_sleep(0.2);", tblA)},
		{Name: "002_b.sql", SQL: fmt.Sprintf("CREATE TABLE %s (id INTEGER PRIMARY KEY);", tblB)},
	}
	opts := migrations.Options{Table: ledger, LockKeyText: "lock_" + suffix}

	var (
		wg          sync.WaitGroup
		repA, repB  migrations.Report
		errA, errB  error
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		repA, errA = migrations.Run(ctx, a, list, opts)
	}()
	go func() {
		defer wg.Done()
		repB, errB = migrations.Run(ctx, b, list, opts)
	}()
	wg.Wait()

	if errA != nil || errB != nil {
		t.Fatalf("concurrent Run failed: errA=%v errB=%v", errA, errB)
	}
	combined := append(append([]string(nil), repA.Applied...), repB.Applied...)
	sort.Strings(combined)
	want := []string{"001_a.sql", "002_b.sql"}
	if !reflect.DeepEqual(combined, want) {
		t.Fatalf("combined applied across concurrent runners = %v, want %v (repA=%#v repB=%#v)", combined, want, repA, repB)
	}
}
