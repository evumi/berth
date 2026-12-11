# PostgreSQL for the panel's own state

By default the panel keeps its state (users, orgs, services, deployments, audit log, ...) in
SQLite: `berth.db` in `--data-dir`. That is the right choice for one machine and needs nothing
else. PostgreSQL is an optional backend for the same state: writes from many panel loops are not
serialized by a single file lock, the database can live on managed storage with its own
replication, backups and point-in-time recovery, and the panel binary no longer depends on the
disk of one machine for its data. Design: [ARCHITECTURE.md](ARCHITECTURE.md#postgresql-store-optional).

This page is about the panel's own state. PostgreSQL **databases that tenants run on Berth** (read
URLs, forced promotion when a primary's node is lost) are in [RECOVERY.md](RECOVERY.md) (in
Chinese, "托管数据库") and [API.md](API.md) "Read URLs", "Forced promotion", and
"Point-in-time recovery (PostgreSQL)". A panel on PostgreSQL does not change any of that.

> **Scope note:** PostgreSQL for panel state is an **optional, single-control-plane backend**
> (not multi-panel HA). Built-in panel self-update, scheduled control-plane DR backups, standby
> promotion, and panel-move automation are SQLite-only and are explicitly refused when running on
> PostgreSQL (see the table below).

Requirements: PostgreSQL 16 or newer, an empty database the panel's role owns (it creates
tables, indexes, functions and triggers). Only **one panel** may use a database: a second one
fails at start. This is not a high-availability setup for the panel itself.

## Using it

```
berth-panel --database-url 'postgres://berth:secret@db.internal:5432/berth?sslmode=verify-full' ...
```

Prefer the environment (`BERTH_DATABASE_URL`) or a file (`--database-url-file`,
`BERTH_DATABASE_URL_FILE`, mode 0600): command-line arguments are visible to other users. Empty
keeps SQLite exactly as before. `--data-dir` is still needed: `master.key`, the CA and the other
key material stay there.

A fresh PostgreSQL panel just starts; the schema is created on first start and upgraded by later
panel versions the same way SQLite's is. The data directory is marked (`store-backend`), so a
later start without the URL refuses instead of creating an empty SQLite panel beside the real one.

## Switching an existing panel

1. Create an empty database and a role for it.
2. Stop the panel (the copy is a snapshot; changes made after it would be lost). Keep a copy of
   the data directory.
3. Copy:

   ```
   berth-panel migrate-db --from /var/lib/berth/panel --to 'postgres://berth:secret@db.internal/berth'
   ```

   `--from` is the data directory or the `berth.db` file; `--to` may also come from
   `BERTH_DATABASE_URL` or `--to-file`. The command snapshots the file (the original is not
   touched), brings the snapshot to this binary's schema, copies every table in one transaction
   and compares the row count of every table on both sides. A non-empty target is refused;
   any failure rolls back and leaves the target empty. It prints each table's row count and
   marks the data directory as a PostgreSQL panel.
4. Start the panel with `--database-url` / `BERTH_DATABASE_URL`. A PostgreSQL panel started on a
   data directory that still has a `berth.db` next to an *empty* database refuses to start and
   tells you to run step 3.
5. Keep `berth.db` until the panel has run for a while, then archive it. Going back is
   `berth-panel` without the URL on a restored copy of the data directory (remove the
   `store-backend` file); changes made on PostgreSQL are not copied back.

## What is different, and what is refused

Backups, recovery and upgrades of the panel itself were built around the SQLite file. With
PostgreSQL they are refused with a message, not half done:

| Feature | With PostgreSQL |
|---|---|
| Scheduled control-plane backups (`--dr-*`), `berth-panel backup` | refused; use `pg_dump` or your provider's backups, and back up `master.key` and `ca/` from the data directory yourself (the database alone cannot be decrypted without `master.key`). For the local 3-year tiered telemetry shards under `<DataDir>/telemetry/` and `<DataDir>/otel/`, use `berth-panel telemetry-backup` and `berth-panel telemetry-restore` (same XChaCha20-Poly1305 encryption, no `berth.db` required), and `berth-panel archive` for optional Parquet cold archives |
| `berth-panel restore` | works as before for archives made on SQLite panels (it writes a new SQLite data directory); there is no archive of a PostgreSQL panel |
| `--standby`, `berth-panel retire`, `berth-panel move-headscale` | refused (they fence, validate or read `berth.db`) |
| Panel move to another node (Settings) | refused with the reason in the panel; run a panel on the new machine against the same database after stopping this one |
| In-panel panel self-update | refused: its rollback restores the `VACUUM INTO` copy of `berth.db` it takes first. Take a `pg_dump`, replace the binary, restart. Agent updates from the panel still work |
| Second panel on the same database | refused at start |

Unchanged: everything tenant-facing (orgs, services, deploys, domains, variables, databases and
their own backups), the audit log, and the epoch fencing between panels and nodes.

Behaviour notes: write transactions are serialized with an advisory lock (the same exclusion
SQLite's `IMMEDIATE` gives), so PostgreSQL does not make a single write transaction faster; it
removes the file lock, the cgo/WAL trade-offs and the single-machine storage. Search by email is
case-insensitive on both engines. The connection pool is 16.

## Running the tests against PostgreSQL

The store suite always runs on SQLite. Set `BERTH_TEST_PG_DSN` to a server where the user can
create and drop databases and it runs on PostgreSQL as well (each test clones a migrated template
database and drops it):

```
BERTH_TEST_PG_DSN='postgres://postgres@127.0.0.1:5432/postgres?sslmode=disable' make test-postgres
```

Use a throwaway server (`initdb -A trust` in a temp directory on a spare port works). Tests that
rewrite the SQLite schema to replay an old migration are SQLite-only. A migration added for
SQLite needs a file with the same name in `internal/panel/store/sqlite/migrations_pg/`;
`TestMigrationHistoriesMatch` and `TestSchemasMatch` fail otherwise.
