# sql-storage-adapter (Go)

Go port of `@framers/sql-storage-adapter`, providing a unified, driver-decoupled SQL storage interface over pure-Go SQLite (`modernc.org/sqlite`) and PostgreSQL (`github.com/jackc/pgx/v5`), with wire-compatible schema migrations.

## Packages

| Package | Import Path | Driver Dependency |
|---|---|---|
| Core contracts, placeholders, splitter, segments, errors, retry | `github.com/framerslab/sql-storage-adapter/go` | None |
| Pure-Go SQLite adapter (WAL, `BEGIN IMMEDIATE`, busy retry) | `github.com/framerslab/sql-storage-adapter/go/sqlite` | `modernc.org/sqlite` |
| PostgreSQL adapter (`pgxpool`, `?` -> `$n`, segments, `LISTEN`/`NOTIFY`) | `github.com/framerslab/sql-storage-adapter/go/postgres` | `github.com/jackc/pgx/v5` |
| Schema migrations & schema helpers (`//go:embed` ready) | `github.com/framerslab/sql-storage-adapter/go/migrations` | None |
| Connection-string / `DATABASE_URL` resolver | `github.com/framerslab/sql-storage-adapter/go/resolver` | `sqlite` + `postgres` |

Import only the backend package your service needs. Core `storage` and `migrations` packages carry zero external driver imports.

## Installation

```bash
go get github.com/framerslab/sql-storage-adapter/go
```

Requires Go 1.25 or later.

## SQLite

Opens a pure-Go SQLite database (no CGo) with `busy_timeout=5s`, `journal_mode=WAL`, `journal_size_limit=64 MiB`, `synchronous=NORMAL`, `BEGIN IMMEDIATE` write transactions, and jittered exponential backoff on `SQLITE_BUSY` / `SQLITE_LOCKED`.

```go
package main

import (
	"context"
	"log"
	"os"

	storage "github.com/framerslab/sql-storage-adapter/go"
	"github.com/framerslab/sql-storage-adapter/go/sqlite"
)

func main() {
	ctx := context.Background()
	if err := os.MkdirAll("./data", 0o755); err != nil {
		log.Fatal(err)
	}
	db, err := sqlite.Open(ctx, sqlite.Options{
		FilePath: "./data/app.sqlite3",
		Segment:  "billing", // opens ./data/app-billing.sqlite3
	})
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()

	if err := db.ExecScript(ctx, `
		CREATE TABLE IF NOT EXISTS invoices (
			id TEXT PRIMARY KEY,
			total INTEGER NOT NULL
		);
	`); err != nil {
		log.Fatal(err)
	}

	err = db.WithWriteTx(ctx, func(tx storage.Tx) error {
		_, err := tx.Exec(ctx, "INSERT INTO invoices (id, total) VALUES ($1, $2)", "inv_1", 4900)
		return err
	})
	if err != nil {
		log.Fatal(err)
	}
}
```

## PostgreSQL

Wraps `pgxpool` with automatic `?` -> `$n` placeholder rewriting (preserving string literals, `E'...'` strings, quoted identifiers, dollar-quoted PL/pgSQL blocks, nested comments, and JSONB `??`, `?|`, `?&`, and parameterless `?` operators), schema-based segment isolation, pinned connections (`WithConnection`), and dedicated `LISTEN`/`NOTIFY`.

```go
package main

import (
	"context"
	"log"

	storage "github.com/framerslab/sql-storage-adapter/go"
	"github.com/framerslab/sql-storage-adapter/go/postgres"
)

func main() {
	ctx := context.Background()
	db, err := postgres.Open(ctx, postgres.Options{
		ConnectionString: "postgresql://adapter:adapter@localhost:5432/adapter_test",
		Segment:          "billing", // creates schema "billing" and sets search_path=billing, public
	})
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()

	stop, err := db.Listen(ctx, "invoice_events", func(payload string) {
		log.Printf("event: %s", payload)
	})
	if err != nil {
		log.Fatal(err)
	}
	defer stop()

	if err := db.Notify(ctx, "invoice_events", `{"id":"inv_1"}`); err != nil {
		log.Fatal(err)
	}
	_ = storage.IsUniqueViolation(err)
}
```

## Schema Migrations (`//go:embed`)

`migrations` shares the exact ledger format, SHA-256 checksums, advisory lock key, and `-- outside transaction` marker with `@framers/sql-storage-adapter` in Node/TypeScript so Go and TypeScript services can migrate and share the same database safely.

```go
package main

import (
	"context"
	"embed"
	"log"

	"github.com/framerslab/sql-storage-adapter/go/migrations"
	"github.com/framerslab/sql-storage-adapter/go/resolver"
)

//go:embed sql/*.sql
var migrationFS embed.FS

func main() {
	ctx := context.Background()
	db, err := resolver.Open(ctx, resolver.OpenOptions{
		AllowEnv: true, // uses DATABASE_URL if postgres://, else SQLite
		FilePath: "./data/app.sqlite3",
	})
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()

	list, err := migrations.ReadFS(migrationFS, "sql", migrations.ReadOptions{
		Dialect: db.Dialect(),
	})
	if err != nil {
		log.Fatal(err)
	}

	report, err := migrations.Run(ctx, db, list, migrations.Options{})
	if err != nil {
		log.Fatal(err)
	}
	log.Printf("applied=%v skipped=%v", report.Applied, report.Skipped)
}
```

## Ledger Compatibility with `@framers/sql-storage-adapter`

| Setting | TypeScript (`@framers/sql-storage-adapter`) | Go (`github.com/framerslab/sql-storage-adapter/go/migrations`) |
|---|---|---|
| Ledger table | `schema_migrations` | `schema_migrations` |
| Columns | `name TEXT PRIMARY KEY`, `checksum TEXT NOT NULL`, `applied_at` | `name TEXT PRIMARY KEY`, `checksum TEXT NOT NULL`, `applied_at` |
| PostgreSQL `applied_at` | `TIMESTAMPTZ NOT NULL DEFAULT now()` | `TIMESTAMPTZ NOT NULL DEFAULT now()` |
| SQLite `applied_at` | `TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))` | `TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))` |
| Checksum algorithm | Lowercase hex SHA-256 of UTF-8 SQL text | Lowercase hex SHA-256 of UTF-8 SQL text |
| Default Postgres lock key | `724313571` (`pg_advisory_xact_lock` / `pg_advisory_lock`) | `724313571` (`pg_advisory_xact_lock` / `pg_advisory_lock`) |
| Text lock key | `hashtext($1)` | `hashtext($1)` via `Options.LockKeyText` |
| Non-transactional DDL marker | `-- outside transaction` | `-- outside transaction` |
| Filename ordering pattern | `^(\d+)_[a-z0-9_]+\.sql$` | `^(\d+)_[a-z0-9_]+\.sql$` |
