package migrate_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/effective-security/xdb"
	"github.com/effective-security/xdb/migrate"
	"github.com/effective-security/xdb/pkg/flake"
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
	// Migrate makes a file:// URL of it
	return filepath.ToSlash(dir)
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
