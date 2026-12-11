package storage_test

import (
	"reflect"
	"testing"

	storage "github.com/framerslab/sql-storage-adapter/go"
)

func TestSplitSQLStatementsPostgres(t *testing.T) {
	tests := []struct {
		name   string
		script string
		want   []string
	}{
		{
			name:   "empty and whitespace and bare semicolons",
			script: "   \n\t ;;; ",
			want:   nil,
		},
		{
			name:   "simple multi-statement script",
			script: "SELECT 1; SELECT 2; SELECT 3;",
			want:   []string{"SELECT 1", "SELECT 2", "SELECT 3"},
		},
		{
			name:   "single-quoted strings with escaped apostrophes and semicolons",
			script: "INSERT INTO t (v) VALUES ('it''s; fine'); SELECT 1",
			want:   []string{"INSERT INTO t (v) VALUES ('it''s; fine')", "SELECT 1"},
		},
		{
			name:   "E-string with escaped quote and semicolon",
			script: `INSERT INTO t (v) VALUES (E'it\'s; fine'); SELECT 1`,
			want:   []string{`INSERT INTO t (v) VALUES (E'it\'s; fine')`, "SELECT 1"},
		},
		{
			name:   "double-quoted identifiers with semicolons",
			script: `SELECT "a""b;c" FROM t; SELECT 1`,
			want:   []string{`SELECT "a""b;c" FROM t`, "SELECT 1"},
		},
		{
			name:   "line comment containing semicolon",
			script: "CREATE TABLE foo (\n  -- comment with ; inside\n  id TEXT PRIMARY KEY\n);\nCREATE INDEX idx ON foo(id)",
			want: []string{
				"CREATE TABLE foo (\n  -- comment with ; inside\n  id TEXT PRIMARY KEY\n)",
				"CREATE INDEX idx ON foo(id)",
			},
		},
		{
			name:   "nested block comments with semicolons",
			script: "SELECT 1 /* outer; /* inner; */ still outer; */ ; SELECT 2",
			want:   []string{"SELECT 1 /* outer; /* inner; */ still outer; */", "SELECT 2"},
		},
		{
			name:   "untagged and tagged dollar-quoted functions",
			script: "CREATE FUNCTION f() RETURNS void AS $func$ BEGIN PERFORM 1; PERFORM 2; END $func$ LANGUAGE plpgsql; INSERT INTO t VALUES ($$a;b$$); SELECT 1",
			want: []string{
				"CREATE FUNCTION f() RETURNS void AS $func$ BEGIN PERFORM 1; PERFORM 2; END $func$ LANGUAGE plpgsql",
				"INSERT INTO t VALUES ($$a;b$$)",
				"SELECT 1",
			},
		},
		{
			name:   "positional $1 $2 are not treated as dollar-quote openers",
			script: "SELECT $1, $2 FROM t WHERE id = $3; SELECT 1",
			want:   []string{"SELECT $1, $2 FROM t WHERE id = $3", "SELECT 1"},
		},
		{
			name:   "postgres BEGIN ATOMIC function body with nested CASE END is not split",
			script: "CREATE FUNCTION add_pos(a int, b int) RETURNS int LANGUAGE SQL BEGIN ATOMIC SELECT CASE WHEN a > 0 THEN a + b ELSE b END; END; SELECT add_pos(1, 2);",
			want: []string{
				"CREATE FUNCTION add_pos(a int, b int) RETURNS int LANGUAGE SQL BEGIN ATOMIC SELECT CASE WHEN a > 0 THEN a + b ELSE b END; END",
				"SELECT add_pos(1, 2)",
			},
		},
		{
			name:   "plain BEGIN transaction still splits normally",
			script: "BEGIN; SELECT 1; COMMIT;",
			want:   []string{"BEGIN", "SELECT 1", "COMMIT"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := storage.SplitSQLStatements(tc.script, storage.DialectPostgres)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("SplitSQLStatements(postgres) =\n  %#v\nwant:\n  %#v", got, tc.want)
			}
		})
	}
}

func TestSplitSQLStatementsSQLite(t *testing.T) {
	script := "PRAGMA foreign_keys = OFF;\n" +
		"CREATE TABLE [a;b] (id INTEGER PRIMARY KEY, \"x;y\" TEXT, `p;q` TEXT);\n" +
		"INSERT INTO [a;b] VALUES (1, 'it''s; fine', 'two'); -- a comment; with a semicolon\n" +
		"/* a block; comment */ PRAGMA foreign_keys = ON;"

	want := []string{
		"PRAGMA foreign_keys = OFF",
		"CREATE TABLE [a;b] (id INTEGER PRIMARY KEY, \"x;y\" TEXT, `p;q` TEXT)",
		"INSERT INTO [a;b] VALUES (1, 'it''s; fine', 'two')",
		"-- a comment; with a semicolon\n/* a block; comment */ PRAGMA foreign_keys = ON",
	}

	got := storage.SplitSQLStatements(script, storage.DialectSQLite)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("SplitSQLStatements(sqlite) =\n  %#v\nwant:\n  %#v", got, want)
	}

	if empty := storage.SplitSQLStatements(" ;; \n", storage.DialectSQLite); len(empty) != 0 {
		t.Fatalf("expected empty slice, got %#v", empty)
	}

	triggerScript := "CREATE TRIGGER log_ins AFTER INSERT ON items BEGIN " +
		"INSERT INTO audit VALUES (NEW.id, CASE WHEN NEW.v > 0 THEN 'pos' ELSE 'neg' END); " +
		"UPDATE counts SET n = n + 1; END; SELECT 1;"
	wantTrigger := []string{
		"CREATE TRIGGER log_ins AFTER INSERT ON items BEGIN " +
			"INSERT INTO audit VALUES (NEW.id, CASE WHEN NEW.v > 0 THEN 'pos' ELSE 'neg' END); " +
			"UPDATE counts SET n = n + 1; END",
		"SELECT 1",
	}
	if got := storage.SplitSQLStatements(triggerScript, storage.DialectSQLite); !reflect.DeepEqual(got, wantTrigger) {
		t.Fatalf("SQLite trigger split =\n  %#v\nwant:\n  %#v", got, wantTrigger)
	}

	if got := storage.SplitSQLStatements("BEGIN; INSERT INTO t VALUES (1); COMMIT;", storage.DialectSQLite); !reflect.DeepEqual(got, []string{"BEGIN", "INSERT INTO t VALUES (1)", "COMMIT"}) {
		t.Fatalf("SQLite plain tx split = %#v", got)
	}
}
