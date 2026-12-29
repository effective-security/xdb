package migrate

import (
	"context"
	"database/sql"
	stderrors "errors"
	"fmt"
	"os"

	"github.com/cockroachdb/errors"
	"github.com/effective-security/xlog"
	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database"

	// register Postgres driver
	_ "github.com/lib/pq"
	// register file driver for migration
	_ "github.com/golang-migrate/migrate/v4/source/file"
)

var logger = xlog.NewPackageLogger("github.com/effective-security/xdb", "migrate")

// Migrate runs the migrations of migrationsDir over one connection of db.
// The connection is closed when Migrate returns, and does not go back to the
// pool: a migration can change its session. The db stays open. When db has a
// pool of its own behind database/sql, which keeps the sessions of closed
// connections, that pool has to reset them.
//
// A positive forceVersion forces that version first. A positive migrateVersion
// migrates to that version, otherwise all migrations are applied. A database
// that is up to date is not an error.
//
// Migrate first waits, without a timeout, for a migration that is running
// elsewhere, to check the version table. When another migration takes the lock
// between that check and the migrations, and holds it longer than
// DefaultLockTimeout of golang-migrate, the error is its ErrLockTimeout.
func Migrate(provider, dbName, migrationsDir string, forceVersion, migrateVersion int, db *sql.DB) error {
	logger.KV(xlog.INFO,
		"provider", provider,
		"db", dbName,
		"status", "load",
		"directory", migrationsDir,
		"forceVersion", forceVersion,
		"migrateVersion", migrateVersion,
	)
	if len(migrationsDir) == 0 {
		return nil
	}

	if _, err := os.Stat(migrationsDir); err != nil {
		return errors.WithMessagef(err, "directory %q inaccessible", migrationsDir)
	}

	run := func(driver database.Driver) error {
		return runMigrations(driver, provider, dbName, migrationsDir, forceVersion, migrateVersion)
	}

	switch provider {
	case "postgres", "pgsql":
		return withPostgres(context.Background(), db, run)
	case "sqlserver":
		return withSQLServer(context.Background(), db, run)
	default:
		return errors.Errorf("unsupported provider: %s", provider)
	}
}

func runMigrations(driver database.Driver, provider, dbName, migrationsDir string, forceVersion, migrateVersion int) error {
	m, err := migrate.NewWithDatabaseInstance(
		fmt.Sprintf("file://%s", migrationsDir),
		provider,
		driver)
	if err != nil {
		return errors.WithStack(err)
	}
	m.Log = migrateLog{}

	version, _, err := m.Version()
	if err != nil && err != migrate.ErrNilVersion {
		return errors.WithStack(err)
	}
	if err == migrate.ErrNilVersion {
		logger.KV(xlog.INFO, "db", dbName, "reason", "initial_state", "version", "nil")
	} else {
		logger.KV(xlog.INFO, "db", dbName, "reason", "initial_state", "version", version)
	}

	if forceVersion > 0 {
		logger.KV(xlog.NOTICE, "db", dbName, "forceVersion", forceVersion)
		err = m.Force(forceVersion)
		if err != nil {
			return errors.WithStack(err)
		}
	}

	if migrateVersion > 0 {
		logger.KV(xlog.NOTICE, "db", dbName, "migrateVersion", migrateVersion)
		err = m.Migrate(uint(migrateVersion))
	} else {
		err = m.Up()
	}

	if err != nil {
		// By identity: the text of a failed migration can have the same words,
		// and errors.Is of cockroachdb also matches by text.
		if stderrors.Is(err, migrate.ErrNoChange) {
			logger.KV(xlog.INFO, "db", dbName, "status", "no_change", "version", version)
			return nil
		}
		return errors.WithStack(err)
	}

	version, _, err = m.Version()
	if err != nil {
		return errors.WithStack(err)
	}

	logger.KV(xlog.NOTICE,
		"provider", provider,
		"db", dbName,
		"status", "changed_state",
		"version", version)

	return nil
}

type migrateLog struct{}

func (migrateLog) Verbose() bool { return true }
func (migrateLog) Printf(format string, v ...any) {
	logger.Debugf(format, v...)
}
