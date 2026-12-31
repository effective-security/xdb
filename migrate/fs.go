package migrate

import (
	"bytes"
	stderrors "errors"
	"io"
	"io/fs"
	"sync/atomic"

	"github.com/cockroachdb/errors"
	"github.com/golang-migrate/migrate/v4/database"
)

// wholeFS opens the files of fsys with their content read, so that a file that
// cannot be read is an error of Open. golang-migrate only logs an error of
// Read, and runs what it has read before it.
type wholeFS struct {
	fsys   fs.FS
	closed atomic.Bool
}

// ReadDir implements fs.ReadDirFS: only the migrations go through Open.
func (w *wholeFS) ReadDir(name string) ([]fs.DirEntry, error) {
	if dir, ok := w.fsys.(fs.ReadDirFS); ok {
		return dir.ReadDir(name)
	}
	// fs.ReadDir ignores the error of Close
	f, err := w.fsys.Open(name)
	if err != nil {
		return nil, err
	}
	dir, ok := f.(fs.ReadDirFile)
	if !ok {
		return nil, stderrors.Join(errors.Errorf("%q is not a folder", name), f.Close())
	}
	entries, err := dir.ReadDir(-1)
	if err = stderrors.Join(err, f.Close()); err != nil {
		return nil, err
	}
	return entries, nil
}

// Open implements fs.FS. Its error is a *fileError.
func (w *wholeFS) Open(name string) (fs.File, error) {
	if w.closed.Load() {
		return nil, newFileError(name, fs.ErrClosed)
	}
	f, err := w.fsys.Open(name)
	if err != nil {
		return nil, newFileError(name, err)
	}
	file, err := readFile(f)
	// a file system can check the content at its end: Close reports it
	if err = stderrors.Join(err, f.Close()); err != nil {
		return nil, newFileError(name, err)
	}
	return file, nil
}

func readFile(f fs.File) (*wholeFile, error) {
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	content, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	return &wholeFile{
		Reader: bytes.NewReader(content),
		info:   info,
	}, nil
}

// close makes the next calls of Open fail.
func (w *wholeFS) close() {
	w.closed.Store(true)
}

// wholeFile is a file of wholeFS.
type wholeFile struct {
	*bytes.Reader
	info fs.FileInfo
}

// Stat implements fs.File.
func (f *wholeFile) Stat() (fs.FileInfo, error) { return f.info, nil }

// Close implements fs.File.
func (f *wholeFile) Close() error { return nil }

// fileError is the error of a migration that cannot be read. It has no Unwrap:
// golang-migrate takes fs.ErrNotExist for a version without the file, and
// records the version as applied. fsDriver.result gives the cause to the caller.
type fileError struct {
	cause error
}

func newFileError(name string, err error) error {
	return &fileError{cause: errors.Wrapf(err, "failed to read migration %q", name)}
}

// Error implements error.
func (e *fileError) Error() string { return e.cause.Error() }

// fsDriver is a driver for migrations of a wholeFS. It keeps its first error
// from golang-migrate, which stops at an error of the driver and never ends the
// goroutines that read the next files. After the error it changes nothing in
// the database and closes the files, so golang-migrate ends at the next file
// that it opens, or after the last.
type fsDriver struct {
	database.Driver
	files *wholeFS
	err   error
}

// SetVersion implements database.Driver.
func (d *fsDriver) SetVersion(version int, dirty bool) error {
	if d.err == nil {
		d.fail(d.Driver.SetVersion(version, dirty))
	}
	return nil
}

// Run implements database.Driver.
func (d *fsDriver) Run(migration io.Reader) error {
	if d.err == nil {
		d.fail(d.Driver.Run(migration))
	}
	// the goroutine of the file ends when all of it is read
	_, _ = io.Copy(io.Discard, migration)
	return nil
}

func (d *fsDriver) fail(err error) {
	if err != nil {
		d.err = err
		d.files.close()
	}
}

// result returns the error of a call of golang-migrate that returned err: that
// of the driver, if any, or the cause of a fileError.
func (d *fsDriver) result(err error) error {
	if d.err != nil {
		return d.err
	}
	var f *fileError
	if stderrors.As(err, &f) {
		return f.cause
	}
	return err
}

// fsLog is the log of golang-migrate for a wholeFS. It ends with the first
// error of the driver: golang-migrate then takes the migrations that do not run
// for finished.
type fsLog struct {
	files *wholeFS
}

// Verbose implements migrate.Logger.
func (fsLog) Verbose() bool { return true }

// Printf implements migrate.Logger.
func (l fsLog) Printf(format string, v ...any) {
	if !l.files.closed.Load() {
		logger.Debugf(format, v...)
	}
}
