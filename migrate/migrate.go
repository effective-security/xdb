package migrate

import (
	"context"
	"database/sql"
	stderrors "errors"
	"fmt"
	"io/fs"
	"os"

	"github.com/cockroachdb/errors"
	"github.com/effective-security/xlog"
	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database"
	"github.com/golang-migrate/migrate/v4/source/iofs"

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

	return migrateDB(provider, db, func(driver database.Driver) error {
		m, err := migrate.NewWithDatabaseInstance(
			fmt.Sprintf("file://%s", migrationsDir),
			provider,
			driver)
		if err != nil {
			return errors.WithStack(err)
		}
		m.Log = migrateLog{}
		return runMigrations(m, provider, dbName, forceVersion, migrateVersion, func(err error) error { return err })
	})
}

// MigrateFS is Migrate with the files in the root of migrations: an embed.FS
// (fs.Sub gives a folder of it), or a file system that checks what it opens. A
// nil migrations runs no migration.
//
// The files are listed once, before db is used. A file is opened while the
// migration before it runs, and read whole before its own: an error of its
// Open, Read or Close is in the chain of the returned error, and its version is
// not recorded. When a migration fails, its error is returned without that of
// the next file, which does not run. The file of the current version is opened
// too. MigrateFS does not use migrations after it returns, and does not close
// it.
func MigrateFS(provider, dbName string, migrations fs.FS, forceVersion, migrateVersion int, db *sql.DB) error {
	logger.KV(xlog.INFO,
		"provider", provider,
		"db", dbName,
		"status", "load",
		"fs", migrations != nil,
		"force_version", forceVersion,
		"migrate_version", migrateVersion,
	)
	if migrations == nil {
		return nil
	}

	files := &wholeFS{fsys: migrations}
	source, err := iofs.New(files, ".")
	if err != nil {
		return errors.WithMessage(err, "failed to list migrations")
	}
	return migrateDB(provider, db, func(driver database.Driver) error {
		d := &fsDriver{
			Driver: driver,
			files:  files,
		}
		m, err := migrate.NewWithInstance("iofs", source, provider, d)
		if err != nil {
			return errors.WithStack(err)
		}
		// the files are in memory: read no more than the next one ahead
		m.PrefetchMigrations = 0
		m.Log = fsLog{files: files}
		return runMigrations(m, provider, dbName, forceVersion, migrateVersion, d.result)
	})
}

// migrateDB calls run with a driver over one connection of db.
func migrateDB(provider string, db *sql.DB, run func(database.Driver) error) error {
	switch provider {
	case "postgres", "pgsql":
		return withPostgres(context.Background(), db, run)
	case "sqlserver":
		return withSQLServer(context.Background(), db, run)
	default:
		return errors.Errorf("unsupported provider: %s", provider)
	}
}

// runMigrations runs the migrations of m. result returns the error for the
// caller from what a call of m that changes the database returned.
func runMigrations(
	m *migrate.Migrate,
	provider, dbName string,
	forceVersion, migrateVersion int,
	result func(error) error,
) error {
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
		err = result(m.Force(forceVersion))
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

	// By identity: the text of a failed migration can have the same words, and
	// errors.Is of cockroachdb also matches by text. Before result, whose error
	// can be one of a file system that wraps ErrNoChange.
	if stderrors.Is(err, migrate.ErrNoChange) {
		logger.KV(xlog.INFO, "db", dbName, "status", "no_change", "version", version)
		return nil
	}
	if err = result(err); err != nil {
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
