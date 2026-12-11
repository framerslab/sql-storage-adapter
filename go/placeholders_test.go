package storage_test

import (
	"reflect"
	"strings"
	"testing"

	storage "github.com/framerslab/sql-storage-adapter/go"
)

func TestToPostgresSQL(t *testing.T) {
	tests := []struct {
		name     string
		query    string
		argCount int
		want     string
	}{
		{
			name:     "simple positional placeholders",
			query:    "SELECT * FROM users WHERE email = ? AND active = ?",
			argCount: 2,
			want:     "SELECT * FROM users WHERE email = $1 AND active = $2",
		},
		{
			name:     "question mark inside single-quoted literal is preserved",
			query:    "INSERT INTO notes (id, label) VALUES (?, 'What should this week hold?')",
			argCount: 1,
			want:     "INSERT INTO notes (id, label) VALUES ($1, 'What should this week hold?')",
		},
		{
			name:     "doubled quote inside string literal",
			query:    "SELECT 'it''s ?' AS t, ?::int AS v",
			argCount: 1,
			want:     "SELECT 'it''s ?' AS t, $1::int AS v",
		},
		{
			name:     "postgres E-string backslash escaped quote",
			query:    `SELECT E'it\'s ?' AS t, ?::int AS v`,
			argCount: 1,
			want:     `SELECT E'it\'s ?' AS t, $1::int AS v`,
		},
		{
			name:     "word ending in E does not start escape string",
			query:    `SELECT 'ok\\' || ?`,
			argCount: 1,
			want:     `SELECT 'ok\\' || $1`,
		},
		{
			name:     "quoted identifier and dollar-quoted string",
			query:    `SELECT ?::int AS "what?", $q$Why? $1 @name$q$ AS t, $$also ?$$ AS u, ?::text`,
			argCount: 2,
			want:     `SELECT $1::int AS "what?", $q$Why? $1 @name$q$ AS t, $$also ?$$ AS u, $2::text`,
		},
		{
			name:     "line comments and nested block comments",
			query:    "SELECT ?::int -- why?\n/* outer ? /* inner ? */ still ? */ + ?::int",
			argCount: 2,
			want:     "SELECT $1::int -- why?\n/* outer ? /* inner ? */ still ? */ + $2::int",
		},
		{
			name:     "parameterless query keeps jsonb ? operator",
			query:    `SELECT '{"a":1}'::jsonb ? 'a' AS has`,
			argCount: 0,
			want:     `SELECT '{"a":1}'::jsonb ? 'a' AS has`,
		},
		{
			name:     "double question mark escapes to jsonb ? operator",
			query:    `SELECT ?::jsonb ?? 'a' AS has, ?::int AS v`,
			argCount: 2,
			want:     `SELECT $1::jsonb ? 'a' AS has, $2::int AS v`,
		},
		{
			name:     "jsonb ?| and ?& stay operators while ?|| and ?&& rewrite",
			query:    `SELECT ?::jsonb ?| array['a','z'], ?::jsonb ?& array['a','b'], ?||'x'::text, ?&&true`,
			argCount: 4,
			want:     `SELECT $1::jsonb ?| array['a','z'], $2::jsonb ?& array['a','b'], $3||'x'::text, $4&&true`,
		},
		{
			name:     "statement already using $n is returned unchanged including ?",
			query:    `SELECT $1::jsonb ? 'a' AS has, $2::int AS v`,
			argCount: 2,
			want:     `SELECT $1::jsonb ? 'a' AS has, $2::int AS v`,
		},
		{
			name:     "identifier containing $1 does not suppress ? rewriting",
			query:    `SELECT price$1, café$1 FROM items WHERE id = ?`,
			argCount: 1,
			want:     `SELECT price$1, café$1 FROM items WHERE id = $1`,
		},
		{
			name:     "no question marks fast path",
			query:    `SELECT 1`,
			argCount: 0,
			want:     `SELECT 1`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := storage.ToPostgresSQL(tc.query, tc.argCount)
			if got != tc.want {
				t.Fatalf("ToPostgresSQL(%q, %d) =\n  %q\nwant:\n  %q", tc.query, tc.argCount, got, tc.want)
			}
		})
	}
}

func TestToSQLiteSQL(t *testing.T) {
	t.Run("reorders and repeats args for $n placeholders", func(t *testing.T) {
		q, args, err := storage.ToSQLiteSQL("SELECT $2 AS b, $1 AS a, $2 AS b2", []any{"A", "B"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if q != "SELECT ? AS b, ? AS a, ? AS b2" {
			t.Fatalf("unexpected query: %q", q)
		}
		wantArgs := []any{"B", "A", "B"}
		if !reflect.DeepEqual(args, wantArgs) {
			t.Fatalf("args = %#v, want %#v", args, wantArgs)
		}
	})

	t.Run("preserves $1 inside string literal, backtick identifier, bracketed identifier, and comments", func(t *testing.T) {
		in := "SELECT '$1' AS t, `$1` AS c, [$1] AS b, [what?] AS q, $1 AS v, json_extract('{\"a\":2}', '$.a') -- $2\n/* $3 */"
		q, args, err := storage.ToSQLiteSQL(in, []any{5})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		wantQ := "SELECT '$1' AS t, `$1` AS c, [$1] AS b, [what?] AS q, ? AS v, json_extract('{\"a\":2}', '$.a') -- $2\n/* $3 */"
		if q != wantQ {
			t.Fatalf("query = %q, want %q", q, wantQ)
		}
		if !reflect.DeepEqual(args, []any{5}) {
			t.Fatalf("args = %#v, want [5]", args)
		}
	})

	t.Run("passes through statements without $n placeholders including UTF-8 identifiers", func(t *testing.T) {
		in := "SELECT café$1 FROM items WHERE id = ? AND price$1 > 0"
		q, args, err := storage.ToSQLiteSQL(in, []any{42})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if q != in {
			t.Fatalf("query changed: %q", q)
		}
		if !reflect.DeepEqual(args, []any{42}) {
			t.Fatalf("args = %#v", args)
		}
	})

	t.Run("refuses mixed ? and $n placeholders", func(t *testing.T) {
		_, _, err := storage.ToSQLiteSQL("SELECT ? AS a, $1 AS b", []any{1})
		if err == nil {
			t.Fatal("expected error for mixed ? and $n placeholders")
		}
		if !strings.Contains(err.Error(), "mixes") {
			t.Fatalf("unexpected error message: %v", err)
		}
	})

	t.Run("refuses out-of-range $0 and $3", func(t *testing.T) {
		if _, _, err := storage.ToSQLiteSQL("SELECT $0", []any{1}); err == nil {
			t.Fatal("expected error for $0")
		}
		if _, _, err := storage.ToSQLiteSQL("SELECT $1, $3", []any{1, 2}); err == nil {
			t.Fatal("expected error for $3 with 2 args")
		}
	})

	t.Run("adjacent $1,$2 without spaces", func(t *testing.T) {
		q, args, err := storage.ToSQLiteSQL("INSERT INTO t VALUES($1,$2)", []any{"x", "y"})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if q != "INSERT INTO t VALUES(?,?)" {
			t.Fatalf("query = %q", q)
		}
		if !reflect.DeepEqual(args, []any{"x", "y"}) {
			t.Fatalf("args = %#v", args)
		}
	})
}
