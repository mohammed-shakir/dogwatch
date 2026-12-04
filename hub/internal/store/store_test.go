package store

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// t0 is the fixed fake date test data uses.
var t0 = time.Date(2000, 1, 3, 12, 0, 0, 0, time.UTC)

func openTest(t *testing.T) *Store {
	t.Helper()
	st, err := Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	st.loc = time.UTC
	st.Raw.loc = time.UTC
	t.Cleanup(func() { st.Close() })
	return st
}

func exec(t *testing.T, st *Store, q string, args ...any) {
	t.Helper()
	if _, err := st.w.Exec(q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func openRO(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", dsn(path, "mode=ro"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func count(t *testing.T, st *Store, q string, args ...any) int {
	t.Helper()
	var n int
	if err := st.w.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}

func TestOpenCreatesSchema(t *testing.T) {
	st := openTest(t)
	ctx := context.Background()

	if v, _ := userVersion(ctx, st.w); v != 1 {
		t.Errorf("user_version %d, want 1", v)
	}
	pragmas := map[string]string{"auto_vacuum": "2", "journal_mode": "wal", "foreign_keys": "1"}
	for name, want := range pragmas {
		var got string
		st.w.QueryRow("PRAGMA " + name).Scan(&got)
		if got != want {
			t.Errorf("PRAGMA %s = %s, want %s", name, got, want)
		}
	}

	rows, err := st.r.Query("SELECT name FROM sqlite_schema WHERE type = 'table' ORDER BY name")
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var n string
		rows.Scan(&n)
		tables = append(tables, n)
	}
	want := []string{"alert", "alert_delivery", "camera", "camera_outage", "camera_setting", "event",
		"health_sample", "login_session", "meta", "monitoring_session", "push_subscription", "rollup_hour",
		"session_camera", "setting", "sound_episode", "state_period", "system_event", "user", "user_setting", "zone"}
	if !slices.Equal(tables, want) {
		t.Errorf("tables\n got %v\nwant %v", tables, want)
	}

	// Every table is STRICT.
	if n := count(t, st, "SELECT count(*) FROM pragma_table_list WHERE schema = 'main' AND name NOT LIKE 'sqlite_%' AND strict = 0"); n != 0 {
		t.Errorf("%d tables are not STRICT", n)
	}

	// Opening again changes nothing and takes no backup.
	dir := st.dir
	st.Close()
	st2, err := Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	st2.Close()
	if entries, _ := os.ReadDir(filepath.Join(dir, backupDirName)); len(entries) != 0 {
		t.Errorf("reopening took a backup: %v", entries)
	}
}

func TestMigrate(t *testing.T) {
	ctx := context.Background()
	db, err := sql.Open("sqlite", dsn(filepath.Join(t.TempDir(), "m.db"), "_txlock=immediate"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	m1 := migration{1, "CREATE TABLE a (x INTEGER) STRICT;"}
	m2 := migration{2, "CREATE TABLE b (y INTEGER) STRICT;"}
	var backups []int
	backup := func(_ context.Context, v int) error { backups = append(backups, v); return nil }

	if err := migrate(ctx, db, []migration{m1}, backup); err != nil {
		t.Fatal(err)
	}
	if len(backups) != 0 {
		t.Errorf("a new database was backed up: %v", backups)
	}
	if err := migrate(ctx, db, []migration{m1, m2}, backup); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(backups, []int{1}) {
		t.Errorf("backups %v, want one of v1 before migrating", backups)
	}
	if v, _ := userVersion(ctx, db); v != 2 {
		t.Errorf("user_version %d, want 2", v)
	}
	err = migrate(ctx, db, []migration{m1}, backup)
	if err == nil || !strings.Contains(err.Error(), "newer than this hub") {
		t.Errorf("an older hub on a newer database: %v", err)
	}

	bad := migration{3, "CREATE TABLE c (z INTEGER) STRICT; CREATE TABLE c (z INTEGER);"}
	if err := migrate(ctx, db, []migration{m1, m2, bad}, backup); err == nil {
		t.Error("a failing migration succeeded")
	}
	if v, _ := userVersion(ctx, db); v != 2 {
		t.Errorf("a failed migration left user_version %d, want 2", v)
	}
	var n int
	db.QueryRow("SELECT count(*) FROM sqlite_schema WHERE name = 'c'").Scan(&n)
	if n != 0 {
		t.Error("a failed migration left its table behind")
	}
}

func TestMigrationsAreNumbered(t *testing.T) {
	ms, err := migrations()
	if err != nil {
		t.Fatal(err)
	}
	if len(ms) == 0 || ms[0].version != 1 {
		t.Fatalf("migrations start at %v", ms)
	}
}

func TestBackupBeforeMigration(t *testing.T) {
	st := openTest(t)
	ctx := context.Background()
	exec(t, st, "INSERT INTO meta (key, value) VALUES ('marker', 'x')")
	ms, err := migrations()
	if err != nil {
		t.Fatal(err)
	}
	next := append(ms, migration{len(ms) + 1, "CREATE TABLE added (x INTEGER) STRICT;"})
	if err := migrate(ctx, st.w, next, st.backupBeforeMigration); err != nil {
		t.Fatal(err)
	}
	names, err := st.backups(preMigrateName)
	if err != nil {
		t.Fatal(err)
	}
	if want := fmt.Sprintf("hub-v%d-", len(ms)); len(names) != 1 || !strings.HasPrefix(names[0], want) {
		t.Fatalf("pre-migration backups %v, want one %s…", names, want)
	}
	b := openRO(t, filepath.Join(st.backupDir(), names[0]))
	if v, _ := userVersion(ctx, b); v != len(ms) {
		t.Errorf("the backup holds schema v%d, want v%d", v, len(ms))
	}
	var marker, added int
	b.QueryRow("SELECT count(*) FROM meta WHERE key = 'marker'").Scan(&marker)
	b.QueryRow("SELECT count(*) FROM sqlite_schema WHERE name = 'added'").Scan(&added)
	if marker != 1 || added != 0 {
		t.Errorf("the backup holds marker %d and added %d, want 1 and 0", marker, added)
	}
}

func TestSchemaConstraints(t *testing.T) {
	st := openTest(t)
	exec(t, st, "INSERT INTO camera (key, name, room, status, stream, created_at) VALUES ('cam1', 'Cam 1', 'Room 1', 'active', 'cam1', 0)")
	exec(t, st, "INSERT INTO zone (camera_id, frigate_name, type) VALUES (1, 'cam1_door', 'door')")
	exec(t, st, "INSERT INTO user (username, display_name, password_hash, created_at, password_changed_at) VALUES ('a', 'A', 'x', 0, 0)")

	bad := map[string]string{
		"zone named like a camera":       "INSERT INTO zone (camera_id, frigate_name, type) VALUES (1, 'cam1', 'bed')",
		"zone renamed like a camera":     "UPDATE zone SET frigate_name = 'cam1'",
		"camera named like a zone":       "INSERT INTO camera (key, name, room, status, stream, created_at) VALUES ('cam1_door', 'x', 'x', 'planned', 'x', 0)",
		"unknown camera status":          "INSERT INTO camera (key, name, room, status, stream, created_at) VALUES ('cam2', 'x', 'x', 'broken', 'x', 0)",
		"unknown zone type":              "INSERT INTO zone (camera_id, frigate_name, type) VALUES (1, 'cam1_sofa', 'sofa')",
		"zone on a missing camera":       "INSERT INTO zone (camera_id, frigate_name, type) VALUES (99, 'cam9_bed', 'bed')",
		"activity state on signal track": "INSERT INTO state_period (track, state, started_at) VALUES ('signal', 'resting', 0)",
		"unknown activity state":         "INSERT INTO state_period (track, state, started_at) VALUES ('activity', 'sleeping', 0)",
		"zones that are not JSON":        "INSERT INTO event (camera_id, frigate_id, source, label, started_at, zones) VALUES (1, 'e1', 'object', 'dog', 0, 'door')",
		"text in an integer column":      "INSERT INTO event (camera_id, frigate_id, source, label, started_at) VALUES (1, 'e2', 'object', 'dog', 'noon')",
		"short token hash":               "INSERT INTO login_session (user_id, token_hash, device, created_at, last_seen_at, expires_at) VALUES (1, x'00', 'phone', 0, 0, 0)",
		"duplicate hourly total":         "INSERT INTO rollup_hour (hour, metric, value) VALUES (0, 'resting_s', 1), (0, 'resting_s', 2)",
		"unknown alert kind":             "INSERT INTO alert (kind, rule, triggered_at, decided_at, label) VALUES ('cat', 'r', 0, 0, 'x')",
	}
	for name, q := range bad {
		if _, err := st.w.Exec(q); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}

	exec(t, st, "INSERT INTO state_period (track, state, camera_id, started_at) VALUES ('activity', 'resting', 1, 0)")
	exec(t, st, "INSERT INTO state_period (track, state, zone_id, started_at) VALUES ('signal', 'at_door', 1, 0)")
	exec(t, st, "INSERT INTO rollup_hour (hour, camera_id, metric, value) VALUES (0, NULL, 'resting_s', 1), (0, 1, 'resting_s', 1)")
}

func TestDeletesFollowLinks(t *testing.T) {
	st := openTest(t)
	exec(t, st, "INSERT INTO camera (key, name, room, status, stream, created_at) VALUES ('cam1', 'Cam 1', 'Room 1', 'active', 'cam1', 0)")
	exec(t, st, "INSERT INTO user (username, display_name, password_hash, created_at, password_changed_at) VALUES ('a', 'A', 'x', 0, 0)")
	exec(t, st, "INSERT INTO event (camera_id, frigate_id, source, label, started_at) VALUES (1, 'e1', 'audio', 'bark', 0)")
	exec(t, st, "INSERT INTO alert (kind, camera_id, event_id, rule, triggered_at, decided_at, label) VALUES ('bark', 1, 1, 'instant', 0, 0, 'Barking')")
	exec(t, st, "INSERT INTO alert_delivery (alert_id, user_id, status) VALUES (1, 1, 'sent')")

	exec(t, st, "DELETE FROM event")
	if n := count(t, st, "SELECT count(*) FROM alert WHERE event_id IS NULL"); n != 1 {
		t.Error("deleting an event did not clear the alert's link")
	}
	exec(t, st, "DELETE FROM alert")
	if n := count(t, st, "SELECT count(*) FROM alert_delivery"); n != 0 {
		t.Error("deleting an alert left its deliveries")
	}
}

func TestSystemEvent(t *testing.T) {
	st := openTest(t)
	if err := st.AddSystemEvent(context.Background(), t0, "backup", "hub-2000-01-03.db"); err != nil {
		t.Fatal(err)
	}
	if n := count(t, st, "SELECT count(*) FROM system_event WHERE at = ? AND kind = 'backup'", t0.UnixMilli()); n != 1 {
		t.Error("system event not stored")
	}
}
