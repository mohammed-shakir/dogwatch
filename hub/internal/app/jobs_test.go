package app

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"dogwatch/hub/internal/store"
)

func TestBackupDue(t *testing.T) {
	at := func(d, hour int) time.Time { return time.Date(2000, 1, d, hour, 0, 0, 0, time.Local) }
	cases := []struct {
		now  time.Time
		last string
		want bool
	}{
		{at(3, 2), "2000-01-02", false}, // before the backup hour
		{at(3, 3), "2000-01-02", true},
		{at(3, 23), "2000-01-02", true}, // the hub was down at night
		{at(3, 4), "2000-01-03", false}, // done today
		{at(3, 12), "", true},           // never backed up
	}
	for _, c := range cases {
		if got := backupDue(c.now, c.last); got != c.want {
			t.Errorf("backupDue(%s, %q) = %v, want %v", c.now.Format(time.DateTime), c.last, got, c.want)
		}
	}
}

func TestJobsBackUpNightly(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2000, 1, 3, 2, 0, 0, 0, time.Local)
	j := &jobs{st: st, now: func() time.Time { return now }}

	j.tick(ctx)
	if day, _ := st.LastBackupDay(); day != "" {
		t.Errorf("backed up before the backup hour: %s", day)
	}
	now = now.Add(time.Hour)
	j.tick(ctx)
	j.tick(ctx)
	now = now.Add(24 * time.Hour)
	j.tick(ctx)

	entries, err := os.ReadDir(filepath.Join(dir, "backups"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if want := []string{"hub-2000-01-03.db", "hub-2000-01-04.db"}; !slices.Equal(names, want) {
		t.Errorf("backups %v, want %v", names, want)
	}

	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "hub.db")+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow("SELECT count(*) FROM system_event WHERE kind = 'backup'").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Errorf("%d backup events, want 2", n)
	}
}
