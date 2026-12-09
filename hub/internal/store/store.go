// Package store keeps the hub's data in SQLite: hub.db for everything the
// hub derives and manages, and one raw file per local day for Frigate's
// messages. Times are Unix milliseconds, UTC.
package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

const (
	dbName        = "hub.db"
	rawDirName    = "raw"
	backupDirName = "backups"
)

type Store struct {
	dir string
	loc *time.Location
	w   *sql.DB // one connection, so writes never wait on each other's locks
	r   *sql.DB
	Raw *RawLog
}

// Open opens the data directory, creating it and the database if needed, and
// migrates the database to the latest schema.
func Open(ctx context.Context, dir string) (*Store, error) {
	for _, d := range []string{dir, filepath.Join(dir, rawDirName), filepath.Join(dir, backupDirName)} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	s := &Store{dir: dir, loc: time.Local}
	path := filepath.Join(dir, dbName)
	// auto_vacuum applies only to a new database, and only when set as the
	// connection opens; on an existing one it changes nothing.
	w, err := sql.Open("sqlite", dsn(path,
		"_pragma=auto_vacuum(INCREMENTAL)", "_pragma=foreign_keys(1)", "_pragma=busy_timeout(5000)",
		"_pragma=journal_mode(WAL)", "_pragma=synchronous(NORMAL)", "_txlock=immediate"))
	if err != nil {
		return nil, err
	}
	w.SetMaxOpenConns(1)
	s.w = w

	ms, err := migrations()
	if err == nil {
		err = migrate(ctx, w, ms, s.backupBeforeMigration)
	}
	if err == nil {
		// Also covers files from before the hub restricted them.
		var old []string
		old, err = filepath.Glob(filepath.Join(dir, backupDirName, "*"))
		err = errors.Join(err, restrict(append(old, path, path+"-wal", path+"-shm")...))
	}
	if err != nil {
		w.Close()
		return nil, err
	}

	r, err := sql.Open("sqlite", dsn(path, "mode=ro", "_pragma=busy_timeout(5000)"))
	if err != nil {
		w.Close()
		return nil, err
	}
	r.SetMaxOpenConns(4)
	s.r = r
	s.Raw = newRawLog(filepath.Join(dir, rawDirName), s.loc)
	return s, nil
}

// Dir is the data directory, which is inside the encrypted container.
func (s *Store) Dir() string { return s.dir }

func (s *Store) Close() error {
	return errors.Join(s.Raw.Close(), s.r.Close(), s.w.Close())
}

// AddSystemEvent records an operational event: the log for anything container
// logs must not hold.
func (s *Store) AddSystemEvent(ctx context.Context, at time.Time, kind, detail string) error {
	return addEvent(ctx, s.w, at, 0, kind, detail)
}

// LastSystemEvent returns the time and kind of the newest operational event
// of one of the kinds; ok is false when there is none.
func (s *Store) LastSystemEvent(ctx context.Context, kinds ...string) (at time.Time, kind string, ok bool, err error) {
	args := make([]any, len(kinds))
	for i, k := range kinds {
		args[i] = k
	}
	q := "SELECT at, kind FROM system_event WHERE kind IN (?" + strings.Repeat(", ?", len(kinds)-1) + ") ORDER BY at DESC, id DESC LIMIT 1"
	var ms int64
	err = s.r.QueryRowContext(ctx, q, args...).Scan(&ms, &kind)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, "", false, nil
	}
	if err != nil {
		return time.Time{}, "", false, err
	}
	return time.UnixMilli(ms), kind, true, nil
}

// restrict makes files readable by the hub's user only. SQLite creates a
// database's -wal and -shm files with the database file's mode.
func restrict(paths ...string) error {
	for _, p := range paths {
		if err := os.Chmod(p, 0o600); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func dsn(path string, params ...string) string {
	return "file:" + path + "?" + strings.Join(params, "&")
}

func userVersion(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) (int, error) {
	var v int
	err := q.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v)
	return v, err
}
