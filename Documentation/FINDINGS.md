# FINDINGS

Known defects that are not fixed yet. Local file, not committed.

| ID | Location | Summary | Severity | Status |
| --- | --- | --- | --- | --- |
| F-001 | `schema/postgres.go`, `postgresQueryForeignKeys` | A key to a partitioned table can reference a partition | LOW | Open |
| F-002 | `migrate/migrate.go`, `Migrate` | A migration of a folder that cannot be read is recorded as applied | MEDIUM | Open |
| F-003 | `migrate/migrate.go`, `Migrate` | A failed migration of a folder leaves goroutines behind | LOW | Open |
| F-004 | `migrate/migrate.go`, `runMigrations` | A file error matching ErrNoChange can make MigrateFS report success | MEDIUM | Open |
| F-005 | `migrate/fs.go`, `wholeFS.Open` | A read failure hides a simultaneous close failure | LOW | Open |

## Details

### F-001: A key to a partitioned table can reference a partition

PostgreSQL adds one `pg_constraint` row per partition of the referenced
table (`conparentid` is the declared key). They have later OIDs, so the last
partition becomes `Column.Ref` instead of the parent table. The former
`information_schema` query returned these rows too. Fix: skip a row whose
parent constraint has the same `conrelid`; keep the inherited keys of the
partitions of the referencing table.

### F-002: A migration of a folder that cannot be read is recorded as applied

golang-migrate only logs an error of Read and runs what it has read before it,
and takes a file that is removed after the folder is listed for a version
without the file. `Migrate` then returns nil with the version recorded, not
dirty. Seen with `1_test.up.sql` as a symbolic link to a folder on PostgreSQL.
`MigrateFS` does not have it (`wholeFS`). Fix: read the folder of `Migrate`
through `wholeFS` too; mind the paths, which are parsed as a `file://` URL now.

### F-003: A failed migration of a folder leaves goroutines behind

golang-migrate reads up to ten files ahead, one goroutine each, and stops to
receive them when a migration fails: they block forever, with their open file.
A process that tries again adds more each time. `MigrateFS` does not have it
(`fsDriver`). Fix: the same as for F-002, read the folder through `MigrateFS`.

### F-004: A file error matching ErrNoChange can make MigrateFS report success

On PostgreSQL, a first migration whose Close returned a verification error
joined with golang-migrate's ErrNoChange left the version table empty but
MigrateFS returned nil. Recognize the no-change result before exposing the
file error's cause.

### F-005: A read failure hides a simultaneous close failure

When Read and Close both fail, only the read error is in the returned chain.
Join the two errors before wrapping them with the migration name.
