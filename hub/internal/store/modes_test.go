package store

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestFilesAreRestricted(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	// Files from before the hub restricted them.
	os.MkdirAll(filepath.Join(dir, backupDirName), 0o700)
	os.WriteFile(filepath.Join(dir, backupDirName, "hub-1999-12-31.db"), nil, 0o644)
	st, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	os.Chmod(filepath.Join(dir, dbName), 0o644)

	st, err = Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	st.loc, st.Raw.loc = time.UTC, time.UTC
	if _, err := st.Backup(ctx, t0); err != nil {
		t.Fatal(err)
	}
	if err := st.Raw.Write(ctx, []RawMessage{{ReceivedAt: t0, Topic: "frigate/available", Payload: []byte("online")}}, nil); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{
		dbName, dbName + "-wal", dbName + "-shm",
		"backups/hub-1999-12-31.db", "backups/hub-2000-01-03.db",
		"raw/2000-01-03.db", "raw/2000-01-03.db-wal", "raw/2000-01-03.db-shm",
	} {
		fi, err := os.Stat(filepath.Join(dir, f))
		if err != nil {
			t.Errorf("%s: %v", f, err)
			continue
		}
		if fi.Mode().Perm() != 0o600 {
			t.Errorf("%s has mode %o, want 600", f, fi.Mode().Perm())
		}
	}
}
