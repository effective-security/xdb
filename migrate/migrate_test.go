package migrate_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/fstest"
	"time"

	"github.com/effective-security/xdb"
	"github.com/effective-security/xdb/migrate"
	"github.com/effective-security/xdb/pkg/flake"
	"github.com/effective-security/xlog"
	gomigrate "github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	XDB_PG_DATASOURCE  = "postgres://postgres:postgres@127.0.0.1:15433?sslmode=disable"
	XDB_SQL_DATASOURCE = "sqlserver://127.0.0.1:11434?user id=sa&password=notUsed123_P"
)

func TestPostgres(t *testing.T) {
	err := migrate.Migrate("postgres", "test", "", 1, 1, nil)
	assert.NoError(t, err)

	err = migrate.Migrate("mssql", "test", "testdata", 1, 1, nil)
	assert.EqualError(t, err, "unsupported provider: mssql")

	assert.Panics(t, func() {
		_ = migrate.Migrate("postgres", "test", "testdata", 1, 1, &sql.DB{})
	})

	provider, err := xdb.NewProvider(
		XDB_PG_DATASOURCE,
		"",
		flake.DefaultIDGenerator,
		&xdb.MigrationConfig{
			Source: "../testdata/sql/postgres/migrations",
		},
	)
	require.NoError(t, err)
	assert.NotNil(t, provider)
	assert.Equal(t, "postgres", provider.Name())
}

// servers lists the data sources of the supported providers with the statement
// that drops a test database, whatever sessions it still has.
var servers = []struct {
	provider   string
	dataSource string
	drop       string
}{
	{
		provider:   "postgres",
		dataSource: XDB_PG_DATASOURCE,
		drop:       "DROP DATABASE %[1]s WITH (FORCE)",
	},
	{
		provider:   "sqlserver",
		dataSource: XDB_SQL_DATASOURCE,
		drop:       "ALTER DATABASE %[1]s SET SINGLE_USER WITH ROLLBACK IMMEDIATE; DROP DATABASE %[1]s",
	},
}

// createDB creates an empty database, dropped at the end of the test, and
// returns its name.
func createDB(t *testing.T, dataSource, drop string) string {
	t.Helper()
	admin, _, _, err := xdb.Open(dataSource, "")
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })

	name := fmt.Sprintf("xdb_migrate_%d", time.Now().UnixNano())
	_, err = admin.Exec("CREATE DATABASE " + name)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := admin.Exec(fmt.Sprintf(drop, name))
		assert.NoError(t, err)
	})
	return name
}

// openDB opens an empty database with a pool of one connection: a connection
// that Migrate keeps, or changes, is the one that the next statement needs.
func openDB(t *testing.T, dataSource, drop string) *sql.DB {
	t.Helper()
	db, _, _, err := xdb.Open(dataSource, createDB(t, dataSource, drop))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1)
	return db
}

// writeMigrations writes the statements as the up migrations 1, 2, ...
func writeMigrations(t *testing.T, statements ...string) string {
	t.Helper()
	dir := t.TempDir()
	for i, s := range statements {
		name := filepath.Join(dir, fmt.Sprintf("%d_test.up.sql", i+1))
		require.NoError(t, os.WriteFile(name, []byte(s), 0o600))
	}
	return dir
}

func TestMigrateReleasesConnection(t *testing.T) {
	const (
		create = "CREATE TABLE t1 (id INT)"
		failed = "INSERT INTO missing VALUES (1)"
	)
	tests := []struct {
		name         string
		statements   []string
		forceVersion int
		runs         int
		wantErr      string
	}{
		{
			name:       "migrated",
			statements: []string{create},
			runs:       1,
		},
		{
			name:       "up to date",
			statements: []string{create},
			runs:       2,
		},
		{
			name:         "forced",
			statements:   []string{failed, create},
			forceVersion: 1,
			runs:         1,
		},
		{
			name:       "failed migration",
			statements: []string{failed},
			runs:       1,
			wantErr:    "missing",
		},
		{
			name:    "no migrations",
			runs:    1,
			wantErr: "first .: file does not exist",
		},
	}
	for _, srv := range servers {
		for _, tc := range tests {
			t.Run(srv.provider+"/"+tc.name, func(t *testing.T) {
				db := openDB(t, srv.dataSource, srv.drop)
				dir := writeMigrations(t, tc.statements...)

				for range tc.runs {
					err := migrate.Migrate(srv.provider, "test", dir, tc.forceVersion, 0, db)
					if tc.wantErr != "" {
						require.ErrorContains(t, err, tc.wantErr)
					} else {
						require.NoError(t, err)
					}
					require.Zero(t, db.Stats().InUse, "Migrate holds a connection")
				}

				// the pool of the caller stays open
				require.NoError(t, db.Ping())
				require.NoError(t, db.Close())
				assert.Zero(t, db.Stats().OpenConnections, "a connection outlasts the DB")
			})
		}
	}
}

// TestMigrateSessionState fails when the session of the migrations goes back
// to the pool: a pg_dump script, for one, clears search_path.
func TestMigrateSessionState(t *testing.T) {
	srv := servers[0]
	db := openDB(t, srv.dataSource, srv.drop)

	var before, after string
	require.NoError(t, db.QueryRow("SHOW search_path").Scan(&before))

	dir := writeMigrations(t, "SELECT pg_catalog.set_config('search_path', '', false)")
	require.NoError(t, migrate.Migrate(srv.provider, "test", dir, 0, 0, db))

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	require.NoError(t, db.QueryRowContext(ctx, "SHOW search_path").Scan(&after))
	assert.Equal(t, before, after)
}

// TestMigrateNoChangeText fails when an error is taken for an up-to-date
// database by its text, which includes the text of the failed migration.
func TestMigrateNoChangeText(t *testing.T) {
	for _, srv := range servers {
		t.Run(srv.provider, func(t *testing.T) {
			db := openDB(t, srv.dataSource, srv.drop)
			dir := writeMigrations(t, "-- no change of the data\nINSERT INTO missing VALUES (1)")

			err := migrate.Migrate(srv.provider, "test", dir, 0, 0, db)
			require.ErrorContains(t, err, "missing")
		})
	}
}

// TestMigrateUnreadableFile fails when a migration of a folder that cannot be
// read is recorded as applied. golang-migrate takes a file that is gone for a
// version without the file, and only logs an error of Read.
func TestMigrateUnreadableFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symbolic links need a privilege on Windows")
	}
	tests := []struct {
		name string
		// target is what the file is a symbolic link to
		target  string
		wantErr error
	}{
		{
			name:    "folder",
			target:  ".",
			wantErr: syscall.EISDIR,
		},
		{
			name:    "missing",
			target:  "missing",
			wantErr: fs.ErrNotExist,
		},
	}
	for _, srv := range servers {
		for _, tc := range tests {
			t.Run(srv.provider+"/"+tc.name, func(t *testing.T) {
				db := openDB(t, srv.dataSource, srv.drop)
				dir := writeMigrations(t, "CREATE TABLE t1 (id INT)")
				require.NoError(t, os.Symlink(tc.target, filepath.Join(dir, "2_test.up.sql")))

				err := migrate.Migrate(srv.provider, "test", dir, 0, 0, db)
				require.ErrorIs(t, err, tc.wantErr)
				assert.ErrorContains(t, err, "2_test.up.sql")
				assert.Zero(t, db.Stats().InUse, "Migrate holds a connection")

				version, dirty := versionOf(t, db)
				assert.Equal(t, 1, version)
				assert.False(t, dirty)
			})
		}
	}
}

// TestMigrateLeavesNoGoroutine fails when a failed migration of a folder leaves
// the goroutines of golang-migrate that read the next files.
func TestMigrateLeavesNoGoroutine(t *testing.T) {
	for _, srv := range servers {
		t.Run(srv.provider, func(t *testing.T) {
			db := openDB(t, srv.dataSource, srv.drop)
			dir := writeMigrations(t, "INSERT INTO missing VALUES (1)", "SELECT 2", "SELECT 3", "SELECT 4")

			before := migrateGoroutines(t)
			err := migrate.Migrate(srv.provider, "test", dir, 0, 0, db)
			require.ErrorContains(t, err, "missing")
			assert.Zero(t, db.Stats().InUse, "Migrate holds a connection")
			assert.Eventually(t, func() bool {
				return migrateGoroutines(t) <= before
			}, 5*time.Second, 10*time.Millisecond, "a goroutine is left behind")

			version, dirty := versionOf(t, db)
			assert.Equal(t, 1, version)
			assert.True(t, dirty)
		})
	}
}

// TestMigrateFolderName fails when the name of the folder is parsed as a URL.
func TestMigrateFolderName(t *testing.T) {
	srv := servers[0]
	for _, name := range []string{"a b", "a%20b", "a#b", "a?b"} {
		t.Run(name, func(t *testing.T) {
			if runtime.GOOS == "windows" && strings.Contains(name, "?") {
				t.Skip("not a file name on Windows")
			}
			db := openDB(t, srv.dataSource, srv.drop)
			dir := filepath.Join(t.TempDir(), name)
			require.NoError(t, os.Rename(writeMigrations(t, "CREATE TABLE t1 (id INT)"), dir))

			require.NoError(t, migrate.Migrate(srv.provider, "test", dir, 0, 0, db))
			version, _ := versionOf(t, db)
			assert.Equal(t, 1, version)
		})
	}
}

// TestMigrateNotFolder checks the error of a folder that cannot be listed.
// There is no DB: it is not reached.
func TestMigrateNotFolder(t *testing.T) {
	file := filepath.Join(writeMigrations(t, "SELECT 1"), "1_test.up.sql")
	err := migrate.Migrate("postgres", "test", file, 0, 0, nil)
	require.ErrorContains(t, err, "failed to list migrations")
}

// TestMigrateRelativeFolder fails when a relative folder is looked up again for
// each file: the working folder can change while a migration runs.
func TestMigrateRelativeFolder(t *testing.T) {
	srv := servers[0]
	db, _, _, err := xdb.Open(srv.dataSource, createDB(t, srv.dataSource, srv.drop))
	require.NoError(t, err)
	defer db.Close()

	// the first migration waits for the lock, and the third file is opened
	// after it
	lock, err := db.Conn(t.Context())
	require.NoError(t, err)
	defer lock.Close()
	_, err = lock.ExecContext(t.Context(), "SELECT pg_advisory_lock(1)")
	require.NoError(t, err)

	t.Chdir(writeMigrations(t, "SELECT pg_advisory_xact_lock(1)", "SELECT 2", "CREATE TABLE t3 (id INT)"))
	res := make(chan error, 1)
	go func() { res <- migrate.Migrate(srv.provider, "test", ".", 0, 0, db) }()
	assert.Eventually(t, func() bool {
		var version int
		err := db.QueryRow("SELECT version FROM schema_migrations").Scan(&version)
		return err == nil && version == 1
	}, 10*time.Second, 10*time.Millisecond)
	t.Chdir(t.TempDir())
	_, err = lock.ExecContext(t.Context(), "SELECT pg_advisory_unlock(1)")
	assert.NoError(t, err)

	require.NoError(t, <-res)
	version, _ := versionOf(t, db)
	assert.Equal(t, 3, version)
}

// closeCounter opens connections that count their Close calls.
type closeCounter struct {
	driver driver.Driver
	dsn    string
	opened atomic.Int32
	closed atomic.Int32
}

func (c *closeCounter) Driver() driver.Driver { return c.driver }

func (c *closeCounter) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.driver.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	c.opened.Add(1)
	return &countedConn{
		Conn:    conn,
		counter: c,
	}, nil
}

type countedConn struct {
	driver.Conn
	counter *closeCounter
}

func (c *countedConn) Close() error {
	c.counter.closed.Add(1)
	return c.Conn.Close()
}

// TestMigrateSQLServerClosesOnce fails when the connection of the migrations
// is closed twice: go-mssqldb then puts its buffer twice in a shared pool, and
// two connections get the same one.
func TestMigrateSQLServerClosesOnce(t *testing.T) {
	srv := servers[1]
	name := createDB(t, srv.dataSource, srv.drop)
	opened, _, dsn, err := xdb.Open(srv.dataSource, name)
	require.NoError(t, err)
	defer opened.Close()

	counter := &closeCounter{
		driver: opened.Driver(),
		dsn:    dsn,
	}
	db := sql.OpenDB(counter)
	defer db.Close()

	dir := writeMigrations(t, "CREATE TABLE t1 (id INT)")
	require.NoError(t, migrate.Migrate(srv.provider, "test", dir, 0, 0, db))
	require.NoError(t, db.Close())
	assert.Equal(t, counter.opened.Load(), counter.closed.Load())
}

// TestMigrateLockTimeout fails when Migrate waits for a lock that another
// migration holds longer than the lock timeout.
func TestMigrateLockTimeout(t *testing.T) {
	timeout := gomigrate.DefaultLockTimeout
	gomigrate.DefaultLockTimeout = time.Second
	t.Cleanup(func() { gomigrate.DefaultLockTimeout = timeout })

	locks := map[string]struct {
		names   []string
		lock    string
		unlock  string
		waiting string
	}{
		"postgres": {
			names:  []string{"public", "schema_migrations"},
			lock:   "SELECT pg_advisory_lock($1)",
			unlock: "SELECT pg_advisory_unlock($1)",
			waiting: `SELECT COUNT(*) FROM pg_locks l JOIN pg_database d ON d.oid = l.database
				WHERE d.datname = current_database() AND l.locktype = 'advisory' AND NOT l.granted`,
		},
		"sqlserver": {
			names:  []string{"dbo"},
			lock:   "EXEC sp_getapplock @Resource = @p1, @LockMode = 'Exclusive', @LockOwner = 'Session', @LockTimeout = -1",
			unlock: "EXEC sp_releaseapplock @Resource = @p1, @LockOwner = 'Session'",
			waiting: `SELECT COUNT(*) FROM sys.dm_tran_locks
				WHERE resource_database_id = DB_ID() AND resource_type = 'APPLICATION' AND request_status = 'WAIT'`,
		},
	}
	for _, srv := range servers {
		t.Run(srv.provider, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()

			name := createDB(t, srv.dataSource, srv.drop)
			db, _, _, err := xdb.Open(srv.dataSource, name)
			require.NoError(t, err)
			defer db.Close()
			others, _, _, err := xdb.Open(srv.dataSource, name)
			require.NoError(t, err)
			defer others.Close()

			l := locks[srv.provider]
			id, err := database.GenerateAdvisoryLockId(name, l.names...)
			require.NoError(t, err)
			waitQueue := func(want int) {
				t.Helper()
				require.Eventually(t, func() bool {
					var n int
					err := others.QueryRowContext(ctx, l.waiting).Scan(&n)
					return err == nil && n == want
				}, 10*time.Second, 10*time.Millisecond)
			}

			// The driver takes the lock to create its table, without a timeout,
			// and the migrations take it again. The queue of the lock gives it
			// to the second session in between.
			first, err := others.Conn(ctx)
			require.NoError(t, err)
			defer first.Close()
			second, err := others.Conn(ctx)
			require.NoError(t, err)
			defer second.Close()

			_, err = first.ExecContext(ctx, l.lock, id)
			require.NoError(t, err)

			dir := writeMigrations(t, "CREATE TABLE t1 (id INT)")
			migrated := make(chan error, 1)
			go func() { migrated <- migrate.Migrate(srv.provider, "test", dir, 0, 0, db) }()
			waitQueue(1)

			locked := make(chan error, 1)
			go func() {
				_, err := second.ExecContext(ctx, l.lock, id)
				locked <- err
			}()
			waitQueue(2)

			_, err = first.ExecContext(ctx, l.unlock, id)
			require.NoError(t, err)
			require.NoError(t, <-locked)

			select {
			case err = <-migrated:
				require.ErrorIs(t, err, gomigrate.ErrLockTimeout)
				assert.Zero(t, db.Stats().InUse, "Migrate holds a connection")
			case <-time.After(5 * time.Second):
				t.Error("Migrate does not return after the lock timeout")
				defer func() { <-migrated }()
			}

			_, err = second.ExecContext(ctx, l.unlock, id)
			require.NoError(t, err)
			if t.Failed() {
				return
			}

			// a timeout leaves nothing behind: the next run migrates
			require.NoError(t, migrate.Migrate(srv.provider, "test", dir, 0, 0, db))
		})
	}
}

// sessionPool opens connections that keep their session open after Close, as a
// pool behind database/sql does.
type sessionPool struct {
	driver   driver.Driver
	dsn      string
	sessions []driver.Conn
	// before runs before each statement, and can fail it
	before func(query string) error
}

func (p *sessionPool) Driver() driver.Driver { return p.driver }

func (p *sessionPool) Connect(context.Context) (driver.Conn, error) {
	conn, err := p.driver.Open(p.dsn)
	if err != nil {
		return nil, err
	}
	p.sessions = append(p.sessions, conn)
	return pooledConn{
		Conn:   conn,
		before: p.before,
	}, nil
}

type pooledConn struct {
	driver.Conn
	before func(query string) error
}

func (pooledConn) Close() error { return nil }

func (c pooledConn) Prepare(query string) (driver.Stmt, error) {
	if err := c.before(query); err != nil {
		return nil, err
	}
	return c.Conn.Prepare(query)
}

// ExecContext runs several statements of lib/pq, which Prepare does not take.
func (c pooledConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	e, ok := c.Conn.(driver.ExecerContext)
	if !ok {
		return nil, driver.ErrSkip
	}
	if err := c.before(query); err != nil {
		return nil, err
	}
	return e.ExecContext(ctx, query, args)
}

// openSessionPool returns a DB of one connection over a sessionPool, and a DB
// to observe it.
func openSessionPool(t *testing.T, dataSource, drop string, before func(query string) error) (db, observer *sql.DB) {
	t.Helper()
	observer, _, dsn, err := xdb.Open(dataSource, createDB(t, dataSource, drop))
	require.NoError(t, err)
	t.Cleanup(func() { _ = observer.Close() })

	pool := &sessionPool{
		driver: observer.Driver(),
		dsn:    dsn,
		before: before,
	}
	db = sql.OpenDB(pool)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() {
		_ = db.Close()
		for _, s := range pool.sessions {
			_ = s.Close()
		}
	})
	return db, observer
}

// heldLocks returns the number of locks of migrations in the database of db.
func heldLocks(t *testing.T, provider string, db *sql.DB) int {
	t.Helper()
	query := map[string]string{
		"postgres": `SELECT COUNT(*) FROM pg_locks l JOIN pg_database d ON d.oid = l.database
			WHERE d.datname = current_database() AND l.locktype = 'advisory'`,
		"sqlserver": `SELECT COUNT(*) FROM sys.dm_tran_locks
			WHERE resource_database_id = DB_ID() AND resource_type = 'APPLICATION'`,
	}[provider]
	var n int
	require.NoError(t, db.QueryRow(query).Scan(&n))
	return n
}

// TestMigrateReleasesLock fails when only the end of the session releases the
// lock of the migrations.
func TestMigrateReleasesLock(t *testing.T) {
	tests := []struct {
		name      string
		statement string
		wantErr   string
	}{
		{
			name:      "migrated",
			statement: "CREATE TABLE t1 (id INT)",
		},
		{
			name:      "failed in a transaction",
			statement: "BEGIN TRANSACTION; INSERT INTO missing VALUES (1); COMMIT;",
			wantErr:   "missing",
		},
	}
	for _, srv := range servers {
		for _, tc := range tests {
			t.Run(srv.provider+"/"+tc.name, func(t *testing.T) {
				db, observer := openSessionPool(t, srv.dataSource, srv.drop, func(string) error { return nil })

				err := migrate.Migrate(srv.provider, "test", writeMigrations(t, tc.statement), 0, 0, db)
				if tc.wantErr != "" {
					require.ErrorContains(t, err, tc.wantErr)
				} else {
					require.NoError(t, err)
				}

				assert.Zero(t, heldLocks(t, srv.provider, observer), "the session holds the lock")
			})
		}
	}
}

// TestMigrateSlowLock fails when golang-migrate takes the lock over the
// connection: it does so in a goroutine, which still uses the connection after
// the timeout when the server is slow to answer.
func TestMigrateSlowLock(t *testing.T) {
	timeout := gomigrate.DefaultLockTimeout
	gomigrate.DefaultLockTimeout = 200 * time.Millisecond
	t.Cleanup(func() { gomigrate.DefaultLockTimeout = timeout })

	for _, srv := range servers {
		t.Run(srv.provider, func(t *testing.T) {
			db, _ := openSessionPool(t, srv.dataSource, srv.drop, func(query string) error {
				if strings.Contains(query, "advisory_lock") || strings.Contains(query, "sp_getapplock") {
					time.Sleep(2 * gomigrate.DefaultLockTimeout)
				}
				return nil
			})
			dir := writeMigrations(t, "CREATE TABLE t1 (id INT)")
			require.NoError(t, migrate.Migrate(srv.provider, "test", dir, 0, 0, db))
		})
	}
}

// TestMigrateLockReleasedInTime fails when a lock that is released before the
// timeout, but after the first attempt, is reported as a timeout. The other
// migration takes the lock before that attempt, and releases it before the next.
func TestMigrateLockReleasedInTime(t *testing.T) {
	timeout := gomigrate.DefaultLockTimeout
	gomigrate.DefaultLockTimeout = 100 * time.Millisecond
	t.Cleanup(func() { gomigrate.DefaultLockTimeout = timeout })

	srv := servers[0]
	var other *sql.Conn
	var id string
	attempts := 0
	db, observer := openSessionPool(t, srv.dataSource, srv.drop, func(query string) error {
		if !strings.Contains(query, "pg_try_advisory_lock") {
			return nil
		}
		attempts++
		var err error
		switch attempts {
		case 1:
			_, err = other.ExecContext(t.Context(), "SELECT pg_advisory_lock($1)", id)
		case 2:
			_, err = other.ExecContext(t.Context(), "SELECT pg_advisory_unlock($1)", id)
		}
		return err
	})
	var name string
	require.NoError(t, observer.QueryRow("SELECT current_database()").Scan(&name))
	var err error
	id, err = database.GenerateAdvisoryLockId(name, "public", "schema_migrations")
	require.NoError(t, err)
	other, err = observer.Conn(t.Context())
	require.NoError(t, err)
	defer other.Close()

	dir := writeMigrations(t, "CREATE TABLE t1 (id INT)")
	require.NoError(t, migrate.Migrate(srv.provider, "test", dir, 0, 0, db))
	assert.Equal(t, 2, attempts)
}

// TestMigrateUnlockError checks that a lock that may still be held is reported,
// and does not hide the error of the migration.
func TestMigrateUnlockError(t *testing.T) {
	tests := []struct {
		name      string
		statement string
		wantErr   string
	}{
		{
			name:      "migrated",
			statement: "CREATE TABLE t1 (id INT)",
			wantErr:   "no release",
		},
		{
			name:      "failed migration",
			statement: "INSERT INTO missing VALUES (1)",
			wantErr:   "missing",
		},
	}
	for _, srv := range servers {
		for _, tc := range tests {
			t.Run(srv.provider+"/"+tc.name, func(t *testing.T) {
				db, observer := openSessionPool(t, srv.dataSource, srv.drop, func(query string) error {
					if strings.Contains(query, "ROLLBACK") {
						return errors.New("no release")
					}
					return nil
				})
				err := migrate.Migrate(srv.provider, "test", writeMigrations(t, tc.statement), 0, 0, db)
				require.ErrorContains(t, err, tc.wantErr)
				if srv.provider == "postgres" {
					// the release is a statement of its own, tried after a
					// failed rollback; SQL Server has both in one batch
					assert.Zero(t, heldLocks(t, srv.provider, observer), "the session holds the lock")
				}
			})
		}
	}
}

// schemaOf returns the columns of the tables in db, and the version of its
// migrations.
func schemaOf(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := db.Query(`SELECT TABLE_NAME, COLUMN_NAME, DATA_TYPE, IS_NULLABLE
		FROM INFORMATION_SCHEMA.COLUMNS
		WHERE TABLE_SCHEMA IN ('public', 'dbo')
		ORDER BY TABLE_NAME, ORDINAL_POSITION`)
	require.NoError(t, err)
	defer rows.Close()

	var res []string
	for rows.Next() {
		var table, column, dataType, nullable string
		require.NoError(t, rows.Scan(&table, &column, &dataType, &nullable))
		res = append(res, strings.Join([]string{table, column, dataType, nullable}, " "))
	}
	require.NoError(t, rows.Err())
	version, dirty := versionOf(t, db)
	return append(res, fmt.Sprintf("version %d dirty %t", version, dirty))
}

// versionOf returns the version of the migrations of db, 0 without one.
func versionOf(t *testing.T, db *sql.DB) (version int, dirty bool) {
	t.Helper()
	err := db.QueryRow("SELECT version, dirty FROM schema_migrations").Scan(&version, &dirty)
	if !errors.Is(err, sql.ErrNoRows) {
		require.NoError(t, err)
	}
	return version, dirty
}

// TestMigrateFS checks that an fs.FS gives the result of the folder with the
// same files.
func TestMigrateFS(t *testing.T) {
	type run struct {
		forceVersion   int
		migrateVersion int
	}
	tests := []struct {
		name        string
		runs        []run
		wantVersion int
	}{
		{
			name:        "all",
			runs:        []run{{}},
			wantVersion: 2,
		},
		{
			name:        "up to date",
			runs:        []run{{}, {}},
			wantVersion: 2,
		},
		{
			name:        "to a version",
			runs:        []run{{migrateVersion: 1}},
			wantVersion: 1,
		},
		{
			name:        "down to a version",
			runs:        []run{{}, {migrateVersion: 1}},
			wantVersion: 1,
		},
		{
			name:        "forced",
			runs:        []run{{forceVersion: 2}},
			wantVersion: 2,
		},
	}
	for _, srv := range servers {
		dir := "../testdata/sql/" + srv.provider + "/migrations"
		for _, tc := range tests {
			t.Run(srv.provider+"/"+tc.name, func(t *testing.T) {
				fromDir := openDB(t, srv.dataSource, srv.drop)
				fromFS := openDB(t, srv.dataSource, srv.drop)

				for _, r := range tc.runs {
					dirErr := migrate.Migrate(srv.provider, "test", dir, r.forceVersion, r.migrateVersion, fromDir)
					fsErr := migrate.MigrateFS(srv.provider, "test", os.DirFS(dir), r.forceVersion, r.migrateVersion, fromFS)
					require.NoError(t, dirErr)
					require.NoError(t, fsErr)
					require.Zero(t, fromFS.Stats().InUse, "MigrateFS holds a connection")
				}

				version, _ := versionOf(t, fromFS)
				assert.Equal(t, tc.wantVersion, version)
				assert.Equal(t, schemaOf(t, fromDir), schemaOf(t, fromFS))
			})
		}
	}
}

// failingFS fails to list its files, or to open, to read or to close one of
// them.
type failingFS struct {
	fs.FS
	file     string
	listErr  error
	openErr  error
	statErr  error
	readErr  error
	closeErr error
}

func (f failingFS) ReadDir(name string) ([]fs.DirEntry, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	return fs.ReadDir(f.FS, name)
}

func (f failingFS) Open(name string) (fs.File, error) {
	if name != f.file {
		return f.FS.Open(name)
	}
	if f.openErr != nil {
		return nil, f.openErr
	}
	file, err := f.FS.Open(name)
	if err != nil {
		return nil, err
	}
	return failingFile{
		File:  file,
		fails: f,
	}, nil
}

// failingFile is a file with the errors of a failingFS. It gives its content,
// and the error of Read in place of its end.
type failingFile struct {
	fs.File
	fails failingFS
}

func (f failingFile) Stat() (fs.FileInfo, error) {
	if f.fails.statErr != nil {
		return nil, f.fails.statErr
	}
	return f.File.Stat()
}

func (f failingFile) Close() error {
	return errors.Join(f.File.Close(), f.fails.closeErr)
}

func (f failingFile) Read(p []byte) (int, error) {
	n, err := f.File.Read(p)
	if err == io.EOF && f.fails.readErr != nil {
		err = f.fails.readErr
	}
	return n, err
}

// TestMigrateFSError fails when a migration that cannot be read is recorded as
// applied. golang-migrate takes fs.ErrNotExist for a version without the file,
// and runs what it has read before an error.
func TestMigrateFSError(t *testing.T) {
	refused, unverified := errors.New("refused"), errors.New("unverified")
	files := fstest.MapFS{
		"1_test.up.sql": {Data: []byte("CREATE TABLE t1 (id INT)")},
		"2_test.up.sql": {Data: []byte("CREATE TABLE t2 (id INT)")},
	}
	tests := []struct {
		name    string
		fsys    failingFS
		wantErr error
		// wantVersion is the last version before the file
		wantVersion int
	}{
		{
			name:        "open",
			fsys:        failingFS{file: "2_test.up.sql", openErr: refused},
			wantErr:     refused,
			wantVersion: 1,
		},
		{
			name:        "open a removed file",
			fsys:        failingFS{file: "2_test.up.sql", openErr: fs.ErrNotExist},
			wantErr:     fs.ErrNotExist,
			wantVersion: 1,
		},
		{
			name:        "stat",
			fsys:        failingFS{file: "2_test.up.sql", statErr: refused},
			wantErr:     refused,
			wantVersion: 1,
		},
		{
			name:        "read",
			fsys:        failingFS{file: "2_test.up.sql", readErr: refused},
			wantErr:     refused,
			wantVersion: 1,
		},
		{
			name:        "close",
			fsys:        failingFS{file: "2_test.up.sql", closeErr: refused},
			wantErr:     refused,
			wantVersion: 1,
		},
		{
			name:        "close after a failed read",
			fsys:        failingFS{file: "2_test.up.sql", readErr: refused, closeErr: unverified},
			wantErr:     unverified,
			wantVersion: 1,
		},
		{
			name:        "read with a failed close",
			fsys:        failingFS{file: "2_test.up.sql", readErr: refused, closeErr: unverified},
			wantErr:     refused,
			wantVersion: 1,
		},
		{
			name: "close the first file with the error of an up-to-date database",
			fsys: failingFS{
				file:     "1_test.up.sql",
				closeErr: errors.Join(unverified, gomigrate.ErrNoChange),
			},
			wantErr: unverified,
		},
		{
			name:        "open with the error of an up-to-date database",
			fsys:        failingFS{file: "2_test.up.sql", openErr: gomigrate.ErrNoChange},
			wantErr:     gomigrate.ErrNoChange,
			wantVersion: 1,
		},
	}
	for _, srv := range servers {
		for _, tc := range tests {
			t.Run(srv.provider+"/"+tc.name, func(t *testing.T) {
				db := openDB(t, srv.dataSource, srv.drop)
				tc.fsys.FS = files

				err := migrate.MigrateFS(srv.provider, "test", tc.fsys, 0, 0, db)
				require.ErrorIs(t, err, tc.wantErr)
				assert.ErrorContains(t, err, tc.fsys.file)
				assert.Zero(t, db.Stats().InUse, "MigrateFS holds a connection")

				version, dirty := versionOf(t, db)
				assert.Equal(t, tc.wantVersion, version)
				assert.False(t, dirty)

				// the next run goes on with the file
				require.NoError(t, migrate.MigrateFS(srv.provider, "test", files, 0, 0, db))
				_, err = db.Exec("SELECT id FROM t2")
				require.NoError(t, err)
			})
		}
	}

	for _, srv := range servers {
		t.Run(srv.provider+"/down", func(t *testing.T) {
			db := openDB(t, srv.dataSource, srv.drop)
			down := fstest.MapFS{
				"2_test.down.sql": {Data: []byte("DROP TABLE t2")},
			}
			maps.Copy(down, files)
			require.NoError(t, migrate.MigrateFS(srv.provider, "test", down, 0, 0, db))

			// the file of the current version, without a look at its down file
			require.ErrorIs(t, migrate.MigrateFS(srv.provider, "test", failingFS{
				FS:      down,
				file:    "2_test.up.sql",
				openErr: fs.ErrNotExist,
			}, 0, 0, db), fs.ErrNotExist)

			err := migrate.MigrateFS(srv.provider, "test", failingFS{
				FS:      down,
				file:    "2_test.down.sql",
				openErr: fs.ErrNotExist,
			}, 0, 1, db)
			require.ErrorIs(t, err, fs.ErrNotExist)
			version, dirty := versionOf(t, db)
			assert.Equal(t, 2, version)
			assert.False(t, dirty)

			require.NoError(t, migrate.MigrateFS(srv.provider, "test", down, 0, 1, db))
			version, _ = versionOf(t, db)
			assert.Equal(t, 1, version)
		})
		t.Run(srv.provider+"/empty", func(t *testing.T) {
			// the error of an empty folder
			db := openDB(t, srv.dataSource, srv.drop)
			err := migrate.MigrateFS(srv.provider, "test", fstest.MapFS{}, 0, 0, db)
			require.ErrorContains(t, err, "first .: file does not exist")
		})
	}

	t.Run("list", func(t *testing.T) {
		// without a DB: the files are listed before it is used
		err := migrate.MigrateFS("postgres", "test", failingFS{FS: files, listErr: refused}, 0, 0, nil)
		require.ErrorIs(t, err, refused)
	})
	t.Run("provider", func(t *testing.T) {
		err := migrate.MigrateFS("mssql", "test", files, 0, 0, nil)
		require.EqualError(t, err, "unsupported provider: mssql")
	})
	t.Run("nil", func(t *testing.T) {
		require.NoError(t, migrate.MigrateFS("postgres", "test", nil, 1, 1, nil))
	})
}

// watchedFS records the files that it opens. It has no ReadDir, so the listing
// opens the root.
type watchedFS struct {
	files fs.FS
	// delay is the time to open the file slow
	slow   string
	delay  time.Duration
	active atomic.Int32

	mu     sync.Mutex
	opened []string
}

func (w *watchedFS) Open(name string) (fs.File, error) {
	w.active.Add(1)
	defer w.active.Add(-1)
	w.mu.Lock()
	w.opened = append(w.opened, name)
	w.mu.Unlock()
	if name == w.slow {
		time.Sleep(w.delay)
	}
	return w.files.Open(name)
}

func (w *watchedFS) openedFiles() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.opened)
}

// migrateGoroutines returns the number of goroutines that golang-migrate has
// started and that have not ended.
func migrateGoroutines(t *testing.T) int {
	t.Helper()
	var stacks strings.Builder
	require.NoError(t, pprof.Lookup("goroutine").WriteTo(&stacks, 2))
	return strings.Count(stacks.String(), "created by github.com/golang-migrate/migrate/v4.(*Migrate)")
}

// debugLog returns the log of the package from now to the end of the test. It
// can be read when no migration runs.
func debugLog(t *testing.T) *strings.Builder {
	t.Helper()
	const repo, pkg = "github.com/effective-security/xdb", "migrate"
	var logs strings.Builder
	formatter := xlog.GetFormatter()
	xlog.SetFormatter(xlog.NewStringFormatter(&logs))
	xlog.SetPackageLogLevel(repo, pkg, xlog.DEBUG)
	t.Cleanup(func() {
		xlog.SetFormatter(formatter)
		xlog.SetPackageLogLevel(repo, pkg, xlog.INFO)
	})
	return &logs
}

// TestMigrateFSAfterFailure fails when MigrateFS leaves something behind after
// a failed migration. golang-migrate reads the next files while a migration
// runs, and does not end the goroutines for them.
func TestMigrateFSAfterFailure(t *testing.T) {
	// the first migration fails after 300ms, when the next file is opened
	wait := map[string]string{
		"postgres":  "SELECT pg_sleep(0.3);",
		"sqlserver": "WAITFOR DELAY '00:00:00.300';",
	}
	tests := []struct {
		name string
		// delay is the time to open the next file
		delay time.Duration
	}{
		{
			name: "next file is read",
		},
		{
			name:  "next file is being opened",
			delay: 800 * time.Millisecond,
		},
	}
	for _, srv := range servers {
		for _, tc := range tests {
			t.Run(srv.provider+"/"+tc.name, func(t *testing.T) {
				db := openDB(t, srv.dataSource, srv.drop)
				fsys := &watchedFS{
					files: fstest.MapFS{
						"1_test.up.sql": {Data: []byte(wait[srv.provider] + " INSERT INTO missing VALUES (1)")},
						"2_test.up.sql": {Data: []byte("CREATE TABLE t2 (id INT)")},
						"3_test.up.sql": {Data: []byte("CREATE TABLE t3 (id INT)")},
					},
					slow:  "2_test.up.sql",
					delay: tc.delay,
				}

				logs := debugLog(t)
				before := migrateGoroutines(t)
				err := migrate.MigrateFS(srv.provider, "test", fsys, 0, 0, db)
				assert.Zero(t, fsys.active.Load(), "a file is opened when MigrateFS returns")
				require.ErrorContains(t, err, "missing")
				opened := fsys.openedFiles()
				assert.Contains(t, opened, "2_test.up.sql", "the test needs the next file")
				assert.NotContains(t, opened, "3_test.up.sql", "a file is opened after the failure")

				assert.Eventually(t, func() bool {
					return migrateGoroutines(t) <= before
				}, 5*time.Second, 10*time.Millisecond, "a goroutine is left behind")
				assert.Equal(t, opened, fsys.openedFiles(), "a file is opened after MigrateFS")
				assert.Contains(t, logs.String(), "Read and execute 1/u")
				assert.NotContains(t, logs.String(), "Finished", "no migration is finished")
				assert.NotContains(t, logs.String(), "Read and execute 2/u", "the next migration is not run")

				// only the failed migration is recorded, and the next do not run
				version, dirty := versionOf(t, db)
				assert.Equal(t, 1, version)
				assert.True(t, dirty)
				var tables int
				require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM INFORMATION_SCHEMA.TABLES
					WHERE TABLE_NAME IN ('t2', 't3')`).Scan(&tables))
				assert.Zero(t, tables)

				var dirtyErr gomigrate.ErrDirty
				require.ErrorAs(t, migrate.MigrateFS(srv.provider, "test", fsys, 0, 0, db), &dirtyErr)
				assert.Equal(t, 1, dirtyErr.Version)
			})
		}
	}
}

// uncheckedDir is a file system without ReadDir whose folders fail to close.
type uncheckedDir struct {
	files fs.FS
	err   error
}

func (u uncheckedDir) Open(name string) (fs.File, error) {
	f, err := u.files.Open(name)
	if err != nil {
		return nil, err
	}
	if dir, ok := f.(fs.ReadDirFile); ok {
		return failingDir{
			ReadDirFile: dir,
			err:         u.err,
		}, nil
	}
	return f, nil
}

type failingDir struct {
	fs.ReadDirFile
	err error
}

func (f failingDir) Close() error {
	return errors.Join(f.ReadDirFile.Close(), f.err)
}

// notDirFS opens a file for every name.
type notDirFS struct {
	fs.FS
}

func (n notDirFS) Open(string) (fs.File, error) {
	return n.FS.Open("1_test.up.sql")
}

// TestMigrateFSListError checks that the files are not used when the root of a
// file system without ReadDir is refused. There is no DB: it is not reached.
func TestMigrateFSListError(t *testing.T) {
	files := fstest.MapFS{
		"1_test.up.sql": {Data: []byte("CREATE TABLE t1 (id INT)")},
	}
	refused := errors.New("refused")
	t.Run("close", func(t *testing.T) {
		err := migrate.MigrateFS("mssql", "test", uncheckedDir{files: files, err: refused}, 0, 0, nil)
		require.ErrorIs(t, err, refused)
	})
	t.Run("not a folder", func(t *testing.T) {
		err := migrate.MigrateFS("mssql", "test", notDirFS{FS: files}, 0, 0, nil)
		require.ErrorContains(t, err, "failed to list migrations")
	})
}

// TestMigrateFSVersionError checks that a version that cannot be recorded is
// an error, whether it is forced or that of a migration.
func TestMigrateFSVersionError(t *testing.T) {
	files := fstest.MapFS{
		"1_test.up.sql": {Data: []byte("CREATE TABLE t1 (id INT)")},
		"2_test.up.sql": {Data: []byte("CREATE TABLE t2 (id INT)")},
	}
	tests := []struct {
		name         string
		forceVersion int
		// failed is the number of the change of the version that fails
		failed     int
		wantTables int
	}{
		{
			name:   "before the migration",
			failed: 1,
		},
		{
			name:       "after the migration",
			failed:     2,
			wantTables: 1,
		},
		{
			name:         "forced",
			forceVersion: 1,
			failed:       1,
		},
	}
	for _, srv := range servers {
		for _, tc := range tests {
			t.Run(srv.provider+"/"+tc.name, func(t *testing.T) {
				changes := 0
				db, observer := openSessionPool(t, srv.dataSource, srv.drop, func(query string) error {
					if strings.Contains(query, "TRUNCATE") {
						changes++
						if changes == tc.failed {
							return errors.New("no version")
						}
					}
					return nil
				})
				err := migrate.MigrateFS(srv.provider, "test", files, tc.forceVersion, 0, db)
				require.ErrorContains(t, err, "no version")

				var tables int
				require.NoError(t, observer.QueryRow(`SELECT COUNT(*) FROM INFORMATION_SCHEMA.TABLES
					WHERE TABLE_NAME IN ('t1', 't2')`).Scan(&tables))
				assert.Equal(t, tc.wantTables, tables)
			})
		}
	}
}

// TestNewProviderMigrations checks which migrations NewProvider runs.
func TestNewProviderMigrations(t *testing.T) {
	const tables = "SELECT COUNT(*) FROM INFORMATION_SCHEMA.TABLES WHERE TABLE_NAME IN ('t1', 'schema_migrations')"
	refused := errors.New("refused")
	files := fstest.MapFS{
		"1_test.up.sql": {Data: []byte("CREATE TABLE t1 (id INT)")},
	}
	for _, srv := range servers {
		t.Run(srv.provider, func(t *testing.T) {
			name := createDB(t, srv.dataSource, srv.drop)
			count := func(cfg *xdb.MigrationConfig) int {
				t.Helper()
				p, err := xdb.NewProvider(srv.dataSource, name, nil, cfg)
				require.NoError(t, err)
				defer p.Close()
				var n int
				require.NoError(t, p.QueryRowContext(t.Context(), tables).Scan(&n))
				return n
			}
			assert.Zero(t, count(nil))
			assert.Zero(t, count(&xdb.MigrationConfig{}), "a config without a source migrates")
			assert.Equal(t, 2, count(&xdb.MigrationConfig{FS: files}))

			_, err := xdb.NewProvider(srv.dataSource, name, nil, &xdb.MigrationConfig{
				FS: failingFS{
					FS:      files,
					file:    "1_test.up.sql",
					openErr: refused,
				},
			})
			require.ErrorIs(t, err, refused)
		})
	}

	for _, srv := range servers {
		t.Run(srv.provider+"/versions", func(t *testing.T) {
			// version 1 fails and version 3 is not reached: only 2 can run
			p, err := xdb.NewProvider(srv.dataSource, createDB(t, srv.dataSource, srv.drop), nil, &xdb.MigrationConfig{
				FS: fstest.MapFS{
					"1_test.up.sql": {Data: []byte("INSERT INTO missing VALUES (1)")},
					"2_test.up.sql": {Data: []byte("CREATE TABLE t2 (id INT)")},
					"3_test.up.sql": {Data: []byte("INSERT INTO missing VALUES (1)")},
				},
				ForceVersion:   1,
				MigrateVersion: 2,
			})
			require.NoError(t, err)
			defer p.Close()
			var version int
			require.NoError(t, p.QueryRowContext(t.Context(), "SELECT version FROM schema_migrations").Scan(&version))
			assert.Equal(t, 2, version)
		})
	}

	t.Run("both", func(t *testing.T) {
		// the address has no server: the config is checked before the DB is opened
		_, err := xdb.NewProvider("postgres://127.0.0.1:1?sslmode=disable", "test", nil, &xdb.MigrationConfig{
			Source: "testdata",
			FS:     files,
		})
		require.EqualError(t, err, "invalid migration config: both Source and FS are set")
	})
}
