package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"time"
)

// Nightly backups are hub-YYYY-MM-DD.db (local date); backups taken before a
// migration are hub-vN-YYYYMMDDTHHMMSS.db, N being the schema they hold.
var (
	nightlyName    = regexp.MustCompile(`^hub-(\d{4}-\d{2}-\d{2})\.db$`)
	preMigrateName = regexp.MustCompile(`^hub-v\d+-\d{8}T\d{6}\.db$`)
)

func (s *Store) backupDir() string { return filepath.Join(s.dir, backupDirName) }

// Backup writes tonight's backup, replacing one already taken today, and
// returns its path.
func (s *Store) Backup(ctx context.Context, now time.Time) (string, error) {
	dest := filepath.Join(s.backupDir(), "hub-"+now.In(s.loc).Format(time.DateOnly)+".db")
	return dest, vacuumInto(ctx, s.r, dest)
}

func (s *Store) backupBeforeMigration(ctx context.Context, version int) error {
	name := fmt.Sprintf("hub-v%d-%s.db", version, time.Now().In(s.loc).Format("20060102T150405"))
	return vacuumInto(ctx, s.w, filepath.Join(s.backupDir(), name))
}

// BackupNow backs up the database in dir without opening it for writing, so
// it can run next to a running hub and never migrates.
func BackupNow(ctx context.Context, dir string, now time.Time) (string, error) {
	path := filepath.Join(dir, dbName)
	if _, err := os.Stat(path); err != nil {
		return "", err
	}
	db, err := sql.Open("sqlite", dsn(path, "mode=ro", "_pragma=busy_timeout(5000)"))
	if err != nil {
		return "", err
	}
	defer db.Close()
	if err := os.MkdirAll(filepath.Join(dir, backupDirName), 0o700); err != nil {
		return "", err
	}
	dest := filepath.Join(dir, backupDirName, "hub-"+now.In(time.Local).Format(time.DateOnly)+".db")
	return dest, vacuumInto(ctx, db, dest)
}

// vacuumInto writes a consistent copy of db to dest, via a temporary file so
// dest is never half written.
func vacuumInto(ctx context.Context, db *sql.DB, dest string) error {
	tmp := dest + ".tmp"
	if err := os.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	_, err := db.ExecContext(ctx, "VACUUM INTO ?", tmp)
	if err == nil {
		err = restrict(tmp)
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, dest)
}

// LastBackupDay returns the local date of the newest nightly backup, or "".
func (s *Store) LastBackupDay() (string, error) {
	days, err := s.backups(nightlyName)
	if err != nil || len(days) == 0 {
		return "", err
	}
	return nightlyName.FindStringSubmatch(days[len(days)-1])[1], nil
}

// PruneBackups keeps the newest keep nightly backups and the newest keep
// pre-migration backups.
func (s *Store) PruneBackups(keep int) ([]string, error) {
	var removed []string
	for _, re := range []*regexp.Regexp{nightlyName, preMigrateName} {
		names, err := s.backups(re)
		if err != nil {
			return removed, err
		}
		for len(names) > keep {
			if err := os.Remove(filepath.Join(s.backupDir(), names[0])); err != nil {
				return removed, err
			}
			removed = append(removed, names[0])
			names = names[1:]
		}
	}
	return removed, nil
}

// backups lists matching backup files, oldest first (the names sort by time).
func (s *Store) backups(re *regexp.Regexp) ([]string, error) {
	entries, err := os.ReadDir(s.backupDir())
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if re.MatchString(e.Name()) {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	return names, nil
}

// Restore replaces the database in dir with a backup, after checking it. The
// current database is kept as hub.db.before-restore. The caller must hold the
// data directory's lock, so no hub is running.
func Restore(ctx context.Context, dir, backup string) error {
	ms, err := migrations()
	if err != nil {
		return err
	}
	if err := checkBackup(ctx, backup, len(ms)); err != nil {
		return err
	}
	path := filepath.Join(dir, dbName)
	if _, err := os.Stat(path); err == nil {
		// Fold the WAL into the file first, so the kept copy is complete.
		cur, err := sql.Open("sqlite", dsn(path, "_pragma=busy_timeout(5000)"))
		if err != nil {
			return err
		}
		_, err = cur.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)")
		cur.Close()
		if err != nil {
			return err
		}
		if err := os.Rename(path, path+".before-restore"); err != nil {
			return err
		}
	}
	for _, f := range []string{path + "-wal", path + "-shm"} {
		if err := os.Remove(f); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if err := copyFile(backup, path+".tmp"); err != nil {
		return err
	}
	if err := os.Rename(path+".tmp", path); err != nil {
		return err
	}
	return syncDir(dir)
}

func checkBackup(ctx context.Context, path string, latest int) error {
	if _, err := os.Stat(path); err != nil {
		return err
	}
	db, err := sql.Open("sqlite", dsn(path, "mode=ro"))
	if err != nil {
		return err
	}
	defer db.Close()
	var result string
	if err := db.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&result); err != nil {
		return fmt.Errorf("%s is not a usable database: %w", path, err)
	}
	if result != "ok" {
		return fmt.Errorf("%s failed the integrity check: %s", path, result)
	}
	v, err := userVersion(ctx, db)
	if err != nil {
		return err
	}
	if v < 1 || v > latest {
		return fmt.Errorf("%s has schema v%d; this hub knows v1 to v%d", path, v, latest)
	}
	return nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
