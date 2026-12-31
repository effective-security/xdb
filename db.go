package xdb

import (
	"cmp"
	"context"
	"database/sql"
	"io"
	"io/fs"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/effective-security/x/configloader"
	"github.com/effective-security/xdb/migrate"
	"github.com/effective-security/xdb/pkg/flake"
)

//go:generate mockgen -source=db.go -destination=./mocks/mockxdb/xdb_mock.go -package mockxdb

// IDGenerator defines an interface to generate unique ID across the cluster
type IDGenerator interface {
	// NextID generates a next unique ID.
	NextID() ID
	IDTime(id uint64) time.Time
}

// Row defines an interface for DB row
type Row interface {
	// Scan copies the columns from the matched row into the values
	// pointed at by dest. See the documentation on Rows.Scan for details.
	// If more than one row matches the query,
	// Scan uses the first row and discards the rest. If no row matches
	// the query, Scan returns ErrNoRows.
	Scan(dest ...any) error
	// Err provides a way for wrapping packages to check for
	// query errors without calling Scan.
	// Err returns the error, if any, that was encountered while running the query.
	// If this error is not nil, this error will also be returned from Scan.
	Err() error
}

// Rows defines an interface for DB rows
type Rows interface {
	io.Closer
	Row

	// Next prepares the next result row for reading with the Scan method. It
	// returns true on success, or false if there is no next result row or an error
	// happened while preparing it. Err should be consulted to distinguish between
	// the two cases.
	//
	// Every call to Scan, even the first one, must be preceded by a call to Next.
	Next() bool
	// NextResultSet prepares the next result set for reading. It reports whether
	// there is further result sets, or false if there is no further result set
	// or if there is an error advancing to it. The Err method should be consulted
	// to distinguish between the two cases.
	//
	// After calling NextResultSet, the Next method should always be called before
	// scanning. If there are further result sets they may not have rows in the result
	// set.
	NextResultSet() bool
}

// RowScanner defines an interface to scan a single row
type RowScanner interface {
	ScanRow(rows Row) error
}

// DB provides interface for Db operations
// It's an interface accepted by Query, QueryRow and Exec methods.
// Both sql.DB, sql.Conn and sql.Tx can be passed as DB interface.
type DB interface {
	// QueryContext executes a query that returns rows, typically a SELECT.
	// The args are for any placeholder parameters in the query.
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	// QueryRowContext executes a query that is expected to return at most one row.
	// QueryRowContext always returns a non-nil value. Errors are deferred until
	// Row's Scan method is called.
	// If the query selects no rows, the *Row's Scan will return ErrNoRows.
	// Otherwise, the *Row's Scan scans the first selected row and discards
	// the rest.
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	// ExecContext executes a query without returning any rows.
	// The args are for any placeholder parameters in the query.
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// Tx provides interface for Tx operations
type Tx interface {
	DB

	Commit() error
	Rollback() error
}

// Provider provides complete DB access
type Provider interface {
	IDGenerator
	DB
	Tx

	// Name returns provider name: postgres, sqlserver, etc
	Name() string
	ConnectionString() string

	// DB returns underlying DB connection
	DB() DB
	// Tx returns underlying DB transaction
	Tx() Tx

	// Close connection and release resources
	Close() (err error)

	BeginTx(ctx context.Context, opts *sql.TxOptions) (Provider, error)
}

// Open returns an SQL connection instance, provider name or error
func Open(dataSource, database string) (*sql.DB, string, string, error) {
	ds, err := configloader.ResolveValue(dataSource)
	if err != nil {
		return nil, "", "", errors.WithMessagef(err, "failed to load config")
	}

	ds = strings.Trim(ds, "\"")
	ds = strings.TrimSpace(ds)

	source, err := ParseConnectionString(ds)
	if err != nil {
		return nil, "", "", err
	}

	ds, err = withDatabase(source.Driver, ds, database)
	if err != nil {
		return nil, source.Driver, ds, err
	}

	d, err := sql.Open(source.Driver, ds)
	if err != nil {
		return nil, source.Driver, ds, errors.WithMessagef(err, "unable to open DB")
	}

	d.SetConnMaxIdleTime(0)
	d.SetConnMaxLifetime(0)

	err = d.Ping()
	if err != nil {
		_ = d.Close()
		return nil, source.Driver, ds, errors.WithMessagef(err, "unable to ping DB")
	}

	return d, source.Driver, ds, nil
}

// withDatabase adds the database name to a data source URL as a query
// parameter: dbname for postgres, database for sqlserver.
func withDatabase(driver, ds, database string) (string, error) {
	if database == "" {
		return ds, nil
	}
	var param string
	switch driver {
	case "sqlserver":
		param = "database"
	case "postgres":
		param = "dbname"
	default:
		return ds, errors.Errorf("unsupported driver %q", driver)
	}
	sep := "&"
	if !strings.Contains(ds, "?") {
		sep = "?"
	}
	return ds + sep + param + "=" + url.QueryEscape(database), nil
}

// MigrationConfig defines the migrations that NewProvider runs: those of
// Source or of FS. To set both is an error, and to set none runs no migration.
type MigrationConfig struct {
	// Source is the folder of the migrations.
	Source string
	// ForceVersion, when positive, forces this version first.
	ForceVersion int
	// MigrateVersion, when positive, is the version to migrate to; otherwise
	// all migrations are applied.
	MigrateVersion int
	// FS has the migrations in its root, see migrate.MigrateFS.
	FS fs.FS
}

// run runs the migrations of c on db, none without a Source and FS.
func (c *MigrationConfig) run(provider, dbName string, db *sql.DB) error {
	if c.FS != nil {
		return migrate.MigrateFS(provider, dbName, c.FS, c.ForceVersion, c.MigrateVersion, db)
	}
	if c.Source == "" {
		return nil
	}
	migrationsDir := c.Source
	if isWindows() {
		migrationsDir = strings.ReplaceAll(migrationsDir, "\\", "/")
	}
	return migrate.Migrate(provider, dbName, migrationsDir, c.ForceVersion, c.MigrateVersion, db)
}

// NewProvider creates a Provider instance.
// It runs the migrations of migrateCfg first, when its Source or FS is set.
// A nil idGen uses flake.DefaultIDGenerator; any type with NextID() uint64,
// such as a github.com/effective-security/x/flake generator, also works.
func NewProvider(dataSource, dbName string, idGen flake.IDGenerator, migrateCfg *MigrationConfig) (Provider, error) {
	if migrateCfg != nil && migrateCfg.Source != "" && migrateCfg.FS != nil {
		return nil, errors.New("invalid migration config: both Source and FS are set")
	}

	d, provider, connstr, err := Open(dataSource, dbName)
	if err != nil {
		return nil, errors.WithMessagef(err, "failed to open DB")
	}

	if migrateCfg != nil {
		if err = migrateCfg.run(provider, dbName, d); err != nil {
			_ = d.Close()
			return nil, errors.WithMessagef(err, "unable to migrate DB")
		}
	}
	p, err := New(provider, d, idGen)
	if err != nil {
		_ = d.Close()
		return nil, errors.WithMessagef(err, "unable to create provider")
	}
	p.WithConnectionString(connstr)
	return p, nil
}

// Source describes connection info
type Source struct {
	Source   string
	Driver   string
	Host     string
	User     string
	Password string
	Database string
	Params   map[string]string
}

// ParseConnectionString return parsed Source from
// sqlserver://username:password@host/instance?param1=value&param2=value
func ParseConnectionString(dataSource string) (*Source, error) {
	ds, err := configloader.ResolveValue(dataSource)
	if err != nil {
		return nil, errors.WithMessagef(err, "failed to load config")
	}
	ds = strings.Trim(ds, "\"")
	ds = strings.TrimSpace(ds)

	u, err := url.Parse(ds)
	if err != nil {
		return nil, errors.WithMessagef(err, "failed to parse DB connection string")
	}
	q := u.Query()
	s := &Source{
		Source:   ds,
		Driver:   u.Scheme,
		Host:     u.Host,
		User:     u.User.Username(),
		Database: cmp.Or(q.Get("dbname"), q.Get("database")),
		Params:   make(map[string]string),
	}
	if pwd, ok := u.User.Password(); ok {
		s.Password = pwd
	}
	for k := range q {
		s.Params[k] = q.Get(k)
	}

	return s, nil
}

func isWindows() bool {
	return os.PathSeparator == '\\' && os.PathListSeparator == ';'
}
