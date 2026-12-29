package migrate

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database"
	"github.com/golang-migrate/migrate/v4/database/postgres"
	"github.com/golang-migrate/migrate/v4/database/sqlserver"
)

// lockRetryPeriod is the longest time between two attempts to take the PostgreSQL lock.
const lockRetryPeriod = 100 * time.Millisecond

// withPostgres calls run with a driver over one connection of db, and closes
// the connection.
func withPostgres(ctx context.Context, db *sql.DB, run func(database.Driver) error) error {
	return withConn(ctx, db, func(conn *sql.Conn) error {
		cfg := &postgres.Config{}
		drv, err := postgres.WithConnection(ctx, conn, cfg)
		if err != nil {
			return errors.WithStack(err)
		}
		id, err := database.GenerateAdvisoryLockId(cfg.DatabaseName, cfg.SchemaName, cfg.MigrationsTable)
		if err != nil {
			return errors.WithStack(err)
		}
		if err = lockPostgres(ctx, conn, id); err != nil {
			return err
		}
		err = run(lockedDriver{Driver: drv})
		return errors.CombineErrors(err, unlockPostgres(ctx, conn, id))
	})
}

// withSQLServer calls run with a driver over one connection of db, and closes
// the connection.
//
// The driver of golang-migrate takes a *sql.DB only: it keeps a connection of
// it, and closes both. It gets a DB of its own over the connection.
func withSQLServer(ctx context.Context, db *sql.DB, run func(database.Driver) error) error {
	return withConn(ctx, db, func(conn *sql.Conn) error {
		return conn.Raw(func(driverConn any) error {
			c, ok := driverConn.(driver.Conn)
			if !ok {
				return errors.Errorf("unsupported connection type: %T", driverConn)
			}
			single := openSingle(db.Driver(), c)
			defer func() { _ = single.Close() }()

			cfg := &sqlserver.Config{}
			drv, err := sqlserver.WithInstance(single, cfg)
			if err != nil {
				return errors.WithStack(err)
			}
			defer func() { _ = drv.Close() }()

			id, err := database.GenerateAdvisoryLockId(cfg.DatabaseName, cfg.SchemaName)
			if err != nil {
				return errors.WithStack(err)
			}
			// drv keeps the connection of single. A second DB over the same
			// connection is safe only because their statements never overlap:
			// drv is used in run alone, and starts nothing that outlasts it.
			locker := openSingle(db.Driver(), c)
			defer func() { _ = locker.Close() }()
			if err = lockSQLServer(ctx, locker, id); err != nil {
				return err
			}
			err = run(lockedDriver{Driver: drv})
			return errors.CombineErrors(err, unlockSQLServer(ctx, locker, id))
		})
	})
}

// lockedDriver is a driver whose session has the lock of the migrations.
//
// golang-migrate calls Lock in a goroutine, and leaves it on the connection
// after its timeout: the connection could then not be closed, or would be used
// twice at a time. So the lock is taken before, and released after.
type lockedDriver struct {
	database.Driver
}

// Lock implements database.Driver.
func (lockedDriver) Lock() error { return nil }

// Unlock implements database.Driver.
func (lockedDriver) Unlock() error { return nil }

// lockPostgres takes the lock of golang-migrate for the session of conn, or
// returns migrate.ErrLockTimeout. An attempt does not wait on the server, so
// the timeout does not depend on a request to cancel.
func lockPostgres(ctx context.Context, conn *sql.Conn, id string) error {
	deadline := time.Now().Add(migrate.DefaultLockTimeout)
	for {
		var locked bool
		err := conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock($1)", id).Scan(&locked)
		if err != nil {
			return errors.Wrap(err, "failed to lock migrations")
		}
		if locked {
			return nil
		}
		// half of the time left: the attempts go on up to the deadline, and
		// none comes after it
		time.Sleep(min(time.Until(deadline)/2, lockRetryPeriod))
		if !time.Now().Before(deadline) {
			return errors.WithStack(migrate.ErrLockTimeout)
		}
	}
}

// unlockPostgres releases the lock of lockPostgres. The end of the connection
// is not enough: the session can outlive it in a pool behind the DB.
func unlockPostgres(ctx context.Context, conn *sql.Conn, id string) error {
	// a failed migration can leave its transaction open, which refuses
	// statements; without a transaction this is a warning
	_, rollbackErr := conn.ExecContext(ctx, "ROLLBACK")

	var unlocked bool
	err := conn.QueryRowContext(ctx, "SELECT pg_advisory_unlock($1)", id).Scan(&unlocked)
	if err == nil && !unlocked {
		err = errors.New("the session does not have the lock")
	}
	return errors.Wrap(errors.CombineErrors(err, rollbackErr), "failed to unlock migrations")
}

// lockSQLServer is lockPostgres for the session of db. The server ends the
// wait.
func lockSQLServer(ctx context.Context, db *sql.DB, id string) error {
	const (
		query = `DECLARE @res int;
EXEC @res = sp_getapplock @Resource = @p1, @LockMode = 'Exclusive', @LockOwner = 'Session', @LockTimeout = @p2;
SELECT @res;`
		timedOut = -1
	)
	var res int
	err := db.QueryRowContext(ctx, query, id, migrate.DefaultLockTimeout.Milliseconds()).Scan(&res)
	switch {
	case err != nil:
		return errors.Wrap(err, "failed to lock migrations")
	case res == timedOut:
		return errors.WithStack(migrate.ErrLockTimeout)
	case res < 0:
		return errors.Errorf("failed to lock migrations: sp_getapplock returned %d", res)
	}
	return nil
}

// unlockSQLServer is unlockPostgres for the session of db.
func unlockSQLServer(ctx context.Context, db *sql.DB, id string) error {
	const query = `DECLARE @res int;
IF @@TRANCOUNT > 0 ROLLBACK;
EXEC @res = sp_releaseapplock @Resource = @p1, @LockOwner = 'Session';
SELECT @res;`
	var res int
	if err := db.QueryRowContext(ctx, query, id).Scan(&res); err != nil {
		return errors.Wrap(err, "failed to unlock migrations")
	}
	if res < 0 {
		return errors.Errorf("failed to unlock migrations: sp_releaseapplock returned %d", res)
	}
	return nil
}

// withConn calls f with a connection of db, and closes the connection instead
// of returning it to the pool.
func withConn(ctx context.Context, db *sql.DB, f func(*sql.Conn) error) error {
	// Ping drops the idle connections that the server closed.
	if err := db.PingContext(ctx); err != nil {
		return errors.WithStack(err)
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return errors.WithStack(err)
	}
	defer func() {
		// database/sql closes a connection that reports ErrBadConn
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
	}()
	return f(conn)
}

// openSingle returns a DB over conn, which stays open when the DB is closed.
func openSingle(drv driver.Driver, conn driver.Conn) *sql.DB {
	return sql.OpenDB(&singleConnector{
		driver: drv,
		conn:   conn,
	})
}

// singleConnector opens a DB over one connection that it does not own.
type singleConnector struct {
	driver driver.Driver
	conn   driver.Conn
}

// Driver implements driver.Connector.
func (c *singleConnector) Driver() driver.Driver {
	return c.driver
}

// Connect returns the connection once: the DB asks for another one only when
// it has lost, or still uses, the first.
func (c *singleConnector) Connect(context.Context) (driver.Conn, error) {
	if c.conn == nil {
		return nil, errors.WithStack(sql.ErrConnDone)
	}
	conn := borrowedConn{Conn: c.conn}
	c.conn = nil
	return conn, nil
}

// borrowedConn leaves the connection open: its owner closes it. A second Close
// of a go-mssqldb connection puts its buffer twice in a shared pool.
type borrowedConn struct {
	driver.Conn
}

// Close implements driver.Conn.
func (borrowedConn) Close() error {
	return nil
}
