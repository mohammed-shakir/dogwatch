package store

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func metaValue(t *testing.T, db *sql.DB) string {
	t.Helper()
	var v string
	if err := db.QueryRow("SELECT value FROM meta WHERE key = 'k'").Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestBackup(t *testing.T) {
	st := openTest(t)
	ctx := context.Background()
	if day, err := st.LastBackupDay(); err != nil || day != "" {
		t.Errorf("LastBackupDay with no backups: %q, %v", day, err)
	}
	exec(t, st, "INSERT INTO meta (key, value) VALUES ('k', 'first')")
	path, err := st.Backup(ctx, t0)
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(path) != "hub-2000-01-03.db" {
		t.Errorf("backup named %s", filepath.Base(path))
	}

	// A second backup the same day replaces the first.
	exec(t, st, "UPDATE meta SET value = 'second'")
	if _, err := st.Backup(ctx, t0); err != nil {
		t.Fatal(err)
	}
	b := openRO(t, path)
	if v := metaValue(t, b); v != "second" {
		t.Errorf("the backup holds %q, want second", v)
	}
	if v, _ := userVersion(ctx, b); v != 1 {
		t.Errorf("the backup holds schema v%d", v)
	}
	if day, _ := st.LastBackupDay(); day != "2000-01-03" {
		t.Errorf("LastBackupDay %q", day)
	}
	if tmp, _ := filepath.Glob(filepath.Join(st.backupDir(), "*.tmp")); len(tmp) != 0 {
		t.Errorf("leftover temporary files: %v", tmp)
	}
}

func TestBackupNow(t *testing.T) {
	st := openTest(t)
	ctx := context.Background()
	exec(t, st, "INSERT INTO meta (key, value) VALUES ('k', 'live')")
	path, err := BackupNow(ctx, st.dir, t0)
	if err != nil {
		t.Fatal(err)
	}
	if v := metaValue(t, openRO(t, path)); v != "live" {
		t.Errorf("the backup holds %q", v)
	}
	if _, err := BackupNow(ctx, t.TempDir(), t0); err == nil {
		t.Error("backing up a directory without a database succeeded")
	}
}

func TestPruneBackups(t *testing.T) {
	st := openTest(t)
	names := []string{
		"hub-2000-01-01.db", "hub-2000-01-02.db", "hub-2000-01-03.db", "hub-2000-01-04.db", "hub-2000-01-05.db",
		"hub-v1-20000101T030000.db", "hub-v1-20000102T030000.db", "hub-v2-20000103T030000.db", "hub-v2-20000104T030000.db",
		"notes.txt",
	}
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(st.backupDir(), n), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	removed, err := st.PruneBackups(3)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"hub-2000-01-01.db", "hub-2000-01-02.db", "hub-v1-20000101T030000.db"}
	if !slices.Equal(removed, want) {
		t.Errorf("removed %v, want %v", removed, want)
	}
	entries, _ := os.ReadDir(st.backupDir())
	if len(entries) != len(names)-len(want) {
		t.Errorf("%d files left, want %d", len(entries), len(names)-len(want))
	}
	if day, _ := st.LastBackupDay(); day != "2000-01-05" {
		t.Errorf("LastBackupDay %q", day)
	}
}

func TestRestore(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	exec(t, st, "INSERT INTO meta (key, value) VALUES ('k', 'backed up')")
	backup, err := st.Backup(ctx, t0)
	if err != nil {
		t.Fatal(err)
	}
	exec(t, st, "UPDATE meta SET value = 'changed'")
	st.Close()

	garbage := filepath.Join(t.TempDir(), "garbage.db")
	os.WriteFile(garbage, []byte(strings.Repeat("not a database ", 100)), 0o600)
	if err := Restore(ctx, dir, garbage); err == nil {
		t.Error("restored a file that is not a database")
	}
	newer := filepath.Join(t.TempDir(), "newer.db")
	db, _ := sql.Open("sqlite", dsn(newer))
	db.Exec("CREATE TABLE x (y INTEGER); PRAGMA user_version = 99")
	db.Close()
	if err := Restore(ctx, dir, newer); err == nil || !strings.Contains(err.Error(), "schema v99") {
		t.Errorf("restoring a newer schema: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, dbName+".before-restore")); err == nil {
		t.Error("a rejected restore moved the database")
	}

	if err := Restore(ctx, dir, backup); err != nil {
		t.Fatal(err)
	}
	st, err = Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if v := metaValue(t, st.r); v != "backed up" {
		t.Errorf("after restore the database holds %q", v)
	}
	if v := metaValue(t, openRO(t, filepath.Join(dir, dbName+".before-restore"))); v != "changed" {
		t.Errorf("the kept database holds %q, want changed", v)
	}
}
