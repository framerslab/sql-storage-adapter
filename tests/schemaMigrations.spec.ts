import { describe, expect, it, afterAll, afterEach, beforeAll } from 'vitest';
import { createHash } from 'node:crypto';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import {
  SCHEMA_MIGRATION_INSUFFICIENT_PRIVILEGE,
  SchemaMigrationPermissionError,
  createDatabase,
  createPostgresAdapter,
  createSqlJsAdapter,
  readSchemaMigrations,
  runSchemaMigrations,
  schemaMigrationStatus,
  withHooks,
  type SchemaMigration,
  type StorageAdapter,
} from '../src/index.js';

// The schema-migration runner applies a folder of SQL files in order, each in
// its own transaction under a lock, records each with its SHA-256, refuses an
// applied file that changed or a ledger row the code lacks, and runs a marked
// file outside a transaction. It runs on PostgreSQL (CI's service, when
// POSTGRES_TEST_URL names it), better-sqlite3 and sql.js, and reads the ledgers
// two existing runners wrote (`schema_migrations` with `checksum`, and
// `_migrations` with `content_hash`).

const POSTGRES_TEST_URL = process.env.POSTGRES_TEST_URL;

const sha256 = (text: string): string => createHash('sha256').update(text).digest('hex');

const recordStatements = <A extends StorageAdapter>(adapter: A) => {
  const statements: string[] = [];
  const hooked = withHooks(adapter, {
    onBeforeQuery: async (context) => {
      statements.push(context.statement);
      return context;
    },
    onBeforeWrite: async (context) => {
      statements.push(context.statement);
      return context;
    },
  });
  return {
    adapter: hooked,
    statements,
    createStatements: () => statements.filter((sql) => /\bCREATE\b/i.test(sql.replace(/'(?:''|[^'])*'/g, ''))),
    clear: () => {
      statements.length = 0;
    },
  };
};

const sqliteEngines: Array<[string, () => Promise<StorageAdapter>]> = [
  ['better-sqlite3', () => createDatabase({ type: 'memory' })],
  [
    'sql.js',
    async () => {
      const adapter = createSqlJsAdapter();
      await adapter.open();
      return adapter;
    },
  ],
];

const engines: Array<[string, () => Promise<StorageAdapter>]> = [...sqliteEngines];
if (POSTGRES_TEST_URL) {
  engines.push([
    'PostgreSQL',
    async () => {
      const adapter = createPostgresAdapter(POSTGRES_TEST_URL);
      await adapter.open();
      return adapter;
    },
  ]);
}

describe('readSchemaMigrations', () => {
  const dirs: string[] = [];
  const folder = (files: Record<string, string>): string => {
    const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'schema-migrations-'));
    dirs.push(dir);
    for (const [name, sql] of Object.entries(files)) {
      fs.mkdirSync(path.dirname(path.join(dir, name)), { recursive: true });
      fs.writeFileSync(path.join(dir, name), sql);
    }
    return dir;
  };

  afterEach(() => {
    for (const dir of dirs.splice(0)) fs.rmSync(dir, { recursive: true, force: true });
  });

  it('reads NNN_ and NNNN_ files in number order, skipping files that are not .sql', async () => {
    const dir = folder({ '010_c.sql': 'SELECT 3;', '002_b.sql': 'SELECT 2;', '0001_a.sql': 'SELECT 1;', 'README.md': '#' });

    expect((await readSchemaMigrations(dir)).map((migration) => migration.name)).toEqual(['0001_a.sql', '002_b.sql', '010_c.sql']);
  });

  it('refuses a name out of form and a number used twice', async () => {
    await expect(readSchemaMigrations(folder({ '001-bad name.sql': 'SELECT 1;' }))).rejects.toThrow(/001-bad name\.sql/);
    await expect(readSchemaMigrations(folder({ '001_a.sql': 'SELECT 1;', '001_b.sql': 'SELECT 2;' }))).rejects.toThrow(/used twice/);
  });

  it("reads the dialect's own folder when it has one, and the shared folder otherwise", async () => {
    const dir = folder({ '001_shared.sql': 'SELECT 1;', 'postgres/001_pg.sql': 'SELECT 2;' });

    expect((await readSchemaMigrations(dir, { dialect: 'postgres' })).map((m) => m.name)).toEqual(['001_pg.sql']);
    expect((await readSchemaMigrations(dir, { dialect: 'sqlite' })).map((m) => m.name)).toEqual(['001_shared.sql']);
  });
});

describe.each(engines)('runSchemaMigrations on %s', (engine, openAdapter) => {
  let db: StorageAdapter;
  const suffix = Math.random().toString(36).slice(2, 8);
  const ledger = `ledger_${suffix}`;
  const notes = `notes_${suffix}`;
  const tags = `tags_${suffix}`;

  const migrations: SchemaMigration[] = [
    { name: '001_notes.sql', sql: `CREATE TABLE ${notes} (id INTEGER PRIMARY KEY, body TEXT NOT NULL);` },
    {
      name: '002_tags.sql',
      sql: `-- two statements and a comment; one transaction
CREATE TABLE ${tags} (id INTEGER PRIMARY KEY, label TEXT NOT NULL);
INSERT INTO ${tags} (id, label) VALUES (1, 'first; with a semicolon');`,
    },
  ];

  beforeAll(async () => {
    db = await openAdapter();
  });

  afterAll(async () => {
    for (const table of [notes, tags, `${notes}_more`, ledger, `schema_migrations_${suffix}`, `_migrations_${suffix}`]) {
      await db.exec(`DROP TABLE IF EXISTS ${table}`).catch(() => undefined);
    }
    await db.close();
  });

  it('applies the migrations in order, records each with its SHA-256, and skips them on the next run', async () => {
    const first = await runSchemaMigrations(db, migrations, { table: ledger });
    const second = await runSchemaMigrations(db, migrations, { table: ledger });

    expect(first.applied).toEqual(['001_notes.sql', '002_tags.sql']);
    expect(second).toMatchObject({ applied: [], skipped: ['001_notes.sql', '002_tags.sql'] });
    expect(await db.all(`SELECT name, checksum FROM ${ledger} ORDER BY name`)).toEqual(
      migrations.map((migration) => ({ name: migration.name, checksum: sha256(migration.sql) })),
    );
    expect(await db.all(`SELECT label FROM ${tags}`)).toEqual([{ label: 'first; with a semicolon' }]);
  });

  it('reports pending, applied, changed and unknown migrations without applying any', async () => {
    const status = await schemaMigrationStatus(
      db,
      [{ ...migrations[0], sql: `${migrations[0].sql}\n-- edited` }, { name: '003_more.sql', sql: 'SELECT 1;' }],
      { table: ledger },
    );

    expect(status).toMatchObject({
      applied: [],
      pending: ['003_more.sql'],
      changed: ['001_notes.sql'],
      unknown: ['002_tags.sql'],
    });
  });

  it('refuses an applied migration that changed, and a ledger row the list lacks, before applying anything', async () => {
    const more = { name: '003_more.sql', sql: `CREATE TABLE ${notes}_more (id INTEGER PRIMARY KEY);` };

    await expect(
      runSchemaMigrations(db, [{ ...migrations[0], sql: `${migrations[0].sql} -- edited` }, migrations[1], more], { table: ledger }),
    ).rejects.toThrow(/001_notes\.sql/);
    await expect(runSchemaMigrations(db, [migrations[0], more], { table: ledger })).rejects.toThrow(/002_tags\.sql/);
    expect(await db.all(`SELECT name FROM ${ledger} WHERE name = '003_more.sql'`)).toEqual([]);

    const ignored = await runSchemaMigrations(db, [migrations[0], more], { table: ledger, unknown: 'ignore' });
    expect(ignored.applied).toEqual(['003_more.sql']);
  });

  it('rolls a failing migration back, records nothing for it, and names it in the error', async () => {
    const failing = {
      name: '004_broken.sql',
      sql: `INSERT INTO ${notes} (id, body) VALUES (7, 'kept only if the file commits');\nINSERT INTO nowhere_${suffix} VALUES (1);`,
    };

    const error = await runSchemaMigrations(db, [...migrations, { name: '003_more.sql', sql: `CREATE TABLE ${notes}_more (id INTEGER PRIMARY KEY);` }, failing], {
      table: ledger,
    }).catch((caught: unknown) => caught);

    expect(String(error)).toMatch(/004_broken\.sql/);
    expect(await db.all(`SELECT id FROM ${notes} WHERE id = 7`)).toEqual([]);
    expect(await db.all(`SELECT name FROM ${ledger} WHERE name = '004_broken.sql'`)).toEqual([]);
  });

  it('reads and extends the ledgers two existing runners wrote', async () => {
    const sayshere = `schema_migrations_${suffix}`;
    const swolski = `_migrations_${suffix}`;
    const timestamp = engine === 'PostgreSQL' ? 'timestamp with time zone DEFAULT now() NOT NULL' : "TEXT DEFAULT (datetime('now')) NOT NULL";
    await db.exec(`CREATE TABLE ${sayshere} (name text PRIMARY KEY, checksum text NOT NULL, applied_at ${timestamp})`);
    await db.exec(`CREATE TABLE ${swolski} (name TEXT PRIMARY KEY, content_hash TEXT NOT NULL, applied_at ${timestamp})`);
    await db.run(`INSERT INTO ${sayshere} (name, checksum) VALUES (?, ?)`, [migrations[0].name, sha256(migrations[0].sql)]);
    await db.run(`INSERT INTO ${swolski} (name, content_hash) VALUES (?, ?)`, [migrations[0].name, sha256(migrations[0].sql)]);
    const next = [migrations[0], { name: '0099_next.sql', sql: 'SELECT 1;' }];

    const fromSayshere = await runSchemaMigrations(db, next, { table: sayshere });
    const fromSwolski = await runSchemaMigrations(db, next, { table: swolski, checksumColumn: 'content_hash' });

    expect(fromSayshere).toMatchObject({ applied: ['0099_next.sql'], skipped: ['001_notes.sql'] });
    expect(fromSwolski).toMatchObject({ applied: ['0099_next.sql'], skipped: ['001_notes.sql'] });
  });

  it('runs a marked file outside a transaction', async () => {
    const outside =
      engine === 'PostgreSQL'
        ? `-- outside transaction\nCREATE INDEX CONCURRENTLY IF NOT EXISTS ${notes}_body ON ${notes} (body);`
        : '-- outside transaction\nVACUUM;';
    const table = `ledger_outside_${suffix}`;

    const report = await runSchemaMigrations(db, [{ name: '001_outside.sql', sql: outside }], { table });
    await db.exec(`DROP TABLE IF EXISTS ${table}`);

    expect(report.applied).toEqual(['001_outside.sql']);
  });

  it('refuses a ledger name that is not an identifier', async () => {
    await expect(runSchemaMigrations(db, migrations, { table: 'ledger; DROP TABLE x' })).rejects.toThrow(/table/);
  });

  it('keeps schemaMigrationStatus read-only when the ledger is missing, and sends no CREATE once the ledger exists', async () => {
    const missingLedger = `missing_ledger_${suffix}`;
    const ownLedger = `noop_ledger_${suffix}`;
    const ownTable = `noop_items_${suffix}`;
    const ownMigrations: SchemaMigration[] = [
      { name: '001_noop_a.sql', sql: `CREATE TABLE ${ownTable} (id INTEGER PRIMARY KEY);` },
      { name: '002_noop_b.sql', sql: `INSERT INTO ${ownTable} (id) VALUES (1);` },
    ];
    const recorded = recordStatements(db);

    try {
      const statusBefore = await schemaMigrationStatus(recorded.adapter, ownMigrations, { table: missingLedger });
      expect(statusBefore).toEqual({
        applied: [],
        pending: ['001_noop_a.sql', '002_noop_b.sql'],
        changed: [],
        unknown: [],
        skipped: [],
      });
      expect(recorded.createStatements()).toEqual([]);

      // Confirm the ledger table was not created by schemaMigrationStatus.
      if (engine === 'PostgreSQL') {
        const exists = await db.get<{ present: boolean }>('SELECT to_regclass(?) IS NOT NULL AS present', [missingLedger]);
        expect(exists?.present).toBe(false);
      } else {
        const exists = await db.get("SELECT 1 AS present FROM sqlite_master WHERE type = 'table' AND name = ?", [missingLedger]);
        expect(exists).toBeNull();
      }

      // Seed a dedicated ledger so this test does not depend on earlier test order.
      await runSchemaMigrations(db, ownMigrations, { table: ownLedger });

      // With the existing ledger already up to date, neither call sends CREATE.
      recorded.clear();
      const statusExisting = await schemaMigrationStatus(recorded.adapter, ownMigrations, { table: ownLedger });
      expect(statusExisting.applied).toEqual(['001_noop_a.sql', '002_noop_b.sql']);
      expect(recorded.createStatements()).toEqual([]);

      recorded.clear();
      const noopRun = await runSchemaMigrations(recorded.adapter, ownMigrations, { table: ownLedger });
      expect(noopRun.applied).toEqual([]);
      expect(noopRun.skipped).toEqual(['001_noop_a.sql', '002_noop_b.sql']);
      expect(recorded.createStatements()).toEqual([]);
    } finally {
      await db.exec(`DROP TABLE IF EXISTS ${ownTable}`).catch(() => undefined);
      await db.exec(`DROP TABLE IF EXISTS ${ownLedger}`).catch(() => undefined);
    }
  });
});

describe.each(sqliteEngines)('runSchemaMigrations on read-only %s', (_engine, openAdapter) => {
  it('succeeds when nothing is pending and throws SchemaMigrationPermissionError when writes are required', async () => {
    const db = await openAdapter();
    try {
      const list: SchemaMigration[] = [
        { name: '001_init.sql', sql: 'CREATE TABLE ro_items (id INTEGER PRIMARY KEY);' },
        { name: '002_more.sql', sql: 'CREATE TABLE ro_more (id INTEGER PRIMARY KEY);' },
      ];
      await runSchemaMigrations(db, [list[0]]);

      // Put the connection in read-only mode (SQLite enforces SQLITE_READONLY on writes).
      await db.exec('PRAGMA query_only = ON');
      const recorded = recordStatements(db);

      expect(await schemaMigrationStatus(recorded.adapter, [list[0]])).toEqual({
        applied: ['001_init.sql'],
        pending: [],
        changed: [],
        unknown: [],
        skipped: [],
      });
      expect(await runSchemaMigrations(recorded.adapter, [list[0]])).toEqual({
        applied: [],
        skipped: ['001_init.sql'],
        pending: [],
        changed: [],
        unknown: [],
      });
      expect(recorded.createStatements()).toEqual([]);

      recorded.clear();
      const pendingStatus = await schemaMigrationStatus(recorded.adapter, list);
      expect(pendingStatus.pending).toEqual(['002_more.sql']);
      expect(recorded.createStatements()).toEqual([]);

      const pendingErr = await runSchemaMigrations(db, list).catch((caught: unknown) => caught);
      expect(pendingErr).toBeInstanceOf(SchemaMigrationPermissionError);
      expect((pendingErr as SchemaMigrationPermissionError).code).toBe(SCHEMA_MIGRATION_INSUFFICIENT_PRIVILEGE);
      expect((pendingErr as SchemaMigrationPermissionError).message).toMatch(/002_more\.sql/);
      expect((pendingErr as SchemaMigrationPermissionError).cause).toBeDefined();

      // Missing ledger under read-only mode: status reports all pending without creating, runner throws the same error.
      recorded.clear();
      const missingStatus = await schemaMigrationStatus(recorded.adapter, list, { table: 'absent_ledger' });
      expect(missingStatus.pending).toEqual(['001_init.sql', '002_more.sql']);
      expect(recorded.createStatements()).toEqual([]);

      const missingErr = await runSchemaMigrations(db, list, { table: 'absent_ledger' }).catch((caught: unknown) => caught);
      expect(missingErr).toBeInstanceOf(SchemaMigrationPermissionError);
      expect((missingErr as SchemaMigrationPermissionError).code).toBe(SCHEMA_MIGRATION_INSUFFICIENT_PRIVILEGE);
      expect((missingErr as SchemaMigrationPermissionError).cause).toBeDefined();
    } finally {
      await db.close();
    }
  });
});

describe.skipIf(!POSTGRES_TEST_URL)('runSchemaMigrations under a login without CREATE privilege on PostgreSQL', () => {
  const url = POSTGRES_TEST_URL as string;
  const suffix = Math.random().toString(36).slice(2, 8);
  const role = `mig_web_${suffix}`;
  const rolePassword = 'mig-web-password';
  const schemas: string[] = [];
  const opened: StorageAdapter[] = [];
  let admin: StorageAdapter;
  let roleUrl: string;

  const track = <A extends StorageAdapter>(adapter: A): A => {
    opened.push(adapter);
    return adapter;
  };

  beforeAll(async () => {
    admin = createPostgresAdapter(url);
    await admin.open();
    await admin.exec(`CREATE ROLE ${role} LOGIN PASSWORD '${rolePassword}'`);
    const parsed = new URL(url);
    parsed.username = role;
    parsed.password = rolePassword;
    roleUrl = parsed.toString();
  });

  afterAll(async () => {
    for (const adapter of opened.splice(0)) {
      await adapter.close().catch(() => undefined);
    }
    await admin.exec(`DROP OWNED BY ${role}`).catch(() => undefined);
    await admin.exec(`DROP ROLE IF EXISTS ${role}`).catch(() => undefined);
    for (const schema of schemas) {
      await admin.exec(`DROP SCHEMA IF EXISTS "${schema}" CASCADE`).catch(() => undefined);
    }
    await admin.close();
  });

  it('answers status and run with zero CREATE statements once the ledger exists, and rejects pending work with SchemaMigrationPermissionError', async () => {
    const seg = `mig_seg_${suffix}`;
    schemas.push(seg);

    const migrator = track(createPostgresAdapter({ connectionString: url, segment: seg }));
    await migrator.open();

    const list: SchemaMigration[] = [
      { name: '001_accounts.sql', sql: 'CREATE TABLE accounts (id INTEGER PRIMARY KEY, name TEXT NOT NULL);' },
      { name: '002_events.sql', sql: 'CREATE TABLE events (id INTEGER PRIMARY KEY, kind TEXT NOT NULL);' },
    ];
    const withheld: SchemaMigration = {
      name: '003_audit.sql',
      sql: "INSERT INTO accounts (id, name) VALUES (1, 'rolled-back');\nCREATE TABLE audit_log (id INTEGER PRIMARY KEY);",
    };
    const withheldDmlOnly: SchemaMigration = {
      name: '003_backfill.sql',
      sql: "INSERT INTO accounts (id, name) VALUES (2, 'must-not-run');",
    };

    const applied = await runSchemaMigrations(migrator, list);
    expect(applied.applied).toEqual(['001_accounts.sql', '002_events.sql']);

    // Grant row access on the segment schema without CREATE.
    await admin.exec(`GRANT USAGE ON SCHEMA "${seg}" TO ${role}`);
    await admin.exec(`GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA "${seg}" TO ${role}`);

    const webRaw = track(createPostgresAdapter({ connectionString: roleUrl, segment: seg }));
    await webRaw.open();
    const web = recordStatements(webRaw);

    // State 1: ledger exists and holds every file.
    const statusAll = await schemaMigrationStatus(web.adapter, list);
    expect(statusAll).toEqual({
      applied: ['001_accounts.sql', '002_events.sql'],
      pending: [],
      changed: [],
      unknown: [],
      skipped: [],
    });
    expect(web.createStatements()).toEqual([]);

    web.clear();
    const runAll = await runSchemaMigrations(web.adapter, list);
    expect(runAll).toEqual({
      applied: [],
      skipped: ['001_accounts.sql', '002_events.sql'],
      pending: [],
      changed: [],
      unknown: [],
    });
    expect(web.createStatements()).toEqual([]);

    // State 2a: ledger exists and one DDL file is withheld.
    web.clear();
    const statusWithheld = await schemaMigrationStatus(web.adapter, [...list, withheld]);
    expect(statusWithheld).toEqual({
      applied: ['001_accounts.sql', '002_events.sql'],
      pending: ['003_audit.sql'],
      changed: [],
      unknown: [],
      skipped: [],
    });
    expect(web.createStatements()).toEqual([]);

    web.clear();
    const runErr = await runSchemaMigrations(web.adapter, [...list, withheld]).catch((caught: unknown) => caught);
    expect(runErr).toBeInstanceOf(SchemaMigrationPermissionError);
    expect((runErr as SchemaMigrationPermissionError).code).toBe(SCHEMA_MIGRATION_INSUFFICIENT_PRIVILEGE);
    expect((runErr as SchemaMigrationPermissionError).message).toMatch(/003_audit\.sql/);
    expect(web.createStatements()).toEqual([]);

    // State 2b: even a pending DML-only file is refused without applying rows under a rows-only login.
    web.clear();
    const dmlErr = await runSchemaMigrations(web.adapter, [...list, withheldDmlOnly]).catch((caught: unknown) => caught);
    expect(dmlErr).toBeInstanceOf(SchemaMigrationPermissionError);
    expect((dmlErr as SchemaMigrationPermissionError).code).toBe(SCHEMA_MIGRATION_INSUFFICIENT_PRIVILEGE);
    expect((dmlErr as SchemaMigrationPermissionError).message).toMatch(/003_backfill\.sql/);
    expect(web.createStatements()).toEqual([]);

    // Confirm neither withheld migration applied rows, created tables, or wrote to the ledger.
    expect(await migrator.all('SELECT id FROM accounts')).toEqual([]);
    expect(await migrator.all("SELECT name FROM schema_migrations WHERE name IN ('003_audit.sql', '003_backfill.sql')")).toEqual([]);
    const auditTable = await migrator.get<{ present: boolean }>(`SELECT to_regclass('"${seg}".audit_log') IS NOT NULL AS present`);
    expect(auditTable?.present).toBe(false);
  });

  it('checks the explicit schema for a schema-qualified ledger table', async () => {
    const qual = `mig_qual_${suffix}`;
    schemas.push(qual);
    await admin.exec(`CREATE SCHEMA "${qual}"`);

    const ledgerTable = `${qual}.custom_ledger`;
    const first: SchemaMigration = { name: '001_init.sql', sql: `CREATE TABLE ${qual}.items (id INTEGER PRIMARY KEY);` };
    const second: SchemaMigration = { name: '002_next.sql', sql: `CREATE TABLE ${qual}.more_items (id INTEGER PRIMARY KEY);` };

    await runSchemaMigrations(admin, [first], { table: ledgerTable });
    await admin.exec(`GRANT USAGE ON SCHEMA "${qual}" TO ${role}`);
    await admin.exec(`GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA "${qual}" TO ${role}`);

    const webRaw = track(createPostgresAdapter(roleUrl));
    await webRaw.open();
    const web = recordStatements(webRaw);

    const status = await schemaMigrationStatus(web.adapter, [first], { table: ledgerTable });
    expect(status.applied).toEqual(['001_init.sql']);
    expect(status.pending).toEqual([]);
    expect(web.createStatements()).toEqual([]);

    web.clear();
    const report = await runSchemaMigrations(web.adapter, [first], { table: ledgerTable });
    expect(report.applied).toEqual([]);
    expect(report.skipped).toEqual(['001_init.sql']);
    expect(web.createStatements()).toEqual([]);

    web.clear();
    const pendingStatus = await schemaMigrationStatus(web.adapter, [first, second], { table: ledgerTable });
    expect(pendingStatus.pending).toEqual(['002_next.sql']);
    expect(web.createStatements()).toEqual([]);

    web.clear();
    const err = await runSchemaMigrations(web.adapter, [first, second], { table: ledgerTable }).catch((caught: unknown) => caught);
    expect(err).toBeInstanceOf(SchemaMigrationPermissionError);
    expect((err as SchemaMigrationPermissionError).code).toBe(SCHEMA_MIGRATION_INSUFFICIENT_PRIVILEGE);
    expect((err as SchemaMigrationPermissionError).message).toMatch(/002_next\.sql/);
    expect(web.createStatements()).toEqual([]);
  });

  it('reports every file as pending without creating when the ledger is missing, and fails runSchemaMigrations with SchemaMigrationPermissionError', async () => {
    const emptySeg = `mig_empty_${suffix}`;
    const isoLedger = `iso_ledger_${suffix}`;
    schemas.push(emptySeg);
    await admin.exec(`CREATE SCHEMA "${emptySeg}"`);
    await admin.exec(`GRANT USAGE ON SCHEMA "${emptySeg}" TO ${role}`);

    // Place a same-named ledger in public to ensure current_schema() is checked rather than falling through search_path.
    await admin.exec(`CREATE TABLE public.${isoLedger} (name TEXT PRIMARY KEY, checksum TEXT NOT NULL, applied_at TIMESTAMPTZ NOT NULL DEFAULT now())`);
    try {
      const list: SchemaMigration[] = [
        { name: '001_first.sql', sql: 'CREATE TABLE first_t (id INTEGER PRIMARY KEY);' },
        { name: '002_second.sql', sql: 'CREATE TABLE second_t (id INTEGER PRIMARY KEY);' },
      ];

      const webRaw = track(createPostgresAdapter({ connectionString: roleUrl, segment: emptySeg }));
      await webRaw.open();
      const web = recordStatements(webRaw);

      const status = await schemaMigrationStatus(web.adapter, list, { table: isoLedger });
      expect(status).toEqual({
        applied: [],
        pending: ['001_first.sql', '002_second.sql'],
        changed: [],
        unknown: [],
        skipped: [],
      });
      expect(web.createStatements()).toEqual([]);

      const err = await runSchemaMigrations(webRaw, list, { table: isoLedger }).catch((caught: unknown) => caught);
      expect(err).toBeInstanceOf(SchemaMigrationPermissionError);
      expect((err as SchemaMigrationPermissionError).code).toBe(SCHEMA_MIGRATION_INSUFFICIENT_PRIVILEGE);
      expect(((err as SchemaMigrationPermissionError).cause as { code?: string } | undefined)?.code).toBe('42501');

      const existsInSegment = await admin.get<{ present: boolean }>(`SELECT to_regclass('"${emptySeg}".${isoLedger}') IS NOT NULL AS present`);
      expect(existsInSegment?.present).toBe(false);
    } finally {
      await admin.exec(`DROP TABLE IF EXISTS public.${isoLedger}`).catch(() => undefined);
    }
  });
});

describe.skipIf(!POSTGRES_TEST_URL)('runSchemaMigrations from two processes at once on PostgreSQL', () => {
  it('applies each migration once', async () => {
    const suffix = Math.random().toString(36).slice(2, 8);
    const [a, b] = [createPostgresAdapter(POSTGRES_TEST_URL as string), createPostgresAdapter(POSTGRES_TEST_URL as string)];
    await a.open();
    await b.open();
    const list: SchemaMigration[] = [
      { name: '001_a.sql', sql: `CREATE TABLE race_a_${suffix} (id INTEGER PRIMARY KEY); SELECT pg_sleep(0.2);` },
      { name: '002_b.sql', sql: `CREATE TABLE race_b_${suffix} (id INTEGER PRIMARY KEY);` },
    ];
    try {
      const [first, second] = await Promise.all([
        runSchemaMigrations(a, list, { table: `race_ledger_${suffix}` }),
        runSchemaMigrations(b, list, { table: `race_ledger_${suffix}` }),
      ]);

      expect([...first.applied, ...second.applied].sort()).toEqual(['001_a.sql', '002_b.sql']);
      expect(await a.all(`SELECT name FROM race_ledger_${suffix} ORDER BY name`)).toEqual([{ name: '001_a.sql' }, { name: '002_b.sql' }]);
    } finally {
      await a.exec(`DROP TABLE IF EXISTS race_a_${suffix}; DROP TABLE IF EXISTS race_b_${suffix}; DROP TABLE IF EXISTS race_ledger_${suffix};`);
      await a.close();
      await b.close();
    }
  });
});
