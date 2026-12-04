package store

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"
)

func ago(d time.Duration) int64 { return t0.Add(-d).UnixMilli() }

func TestRetainSessions(t *testing.T) {
	st := openTest(t)
	exec(t, st, "INSERT INTO user (username, display_name, password_hash, created_at, password_changed_at) VALUES ('a', 'A', 'x', 0, 0)")
	token := func(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }
	// Expired 31 days ago; revoked 31 days ago; expired 29 days ago; current.
	exec(t, st, `INSERT INTO login_session (user_id, token_hash, device, created_at, last_seen_at, expires_at, revoked_at) VALUES
		(1, ?, 'a', 0, 0, ?, NULL), (1, ?, 'b', 0, 0, ?, ?), (1, ?, 'c', 0, 0, ?, NULL), (1, ?, 'd', 0, 0, ?, NULL)`,
		token(1), ago(31*day), token(2), ago(-30*day), ago(31*day), token(3), ago(29*day), token(4), ago(-30*day))
	exec(t, st, "INSERT INTO push_subscription (user_id, login_session_id, endpoint, p256dh, auth, created_at) VALUES (1, 1, 'https://push.example/1', 'k', 'a', 0)")

	rep, err := st.Retain(context.Background(), t0)
	if err != nil {
		t.Fatal(err)
	}
	if rep.SessionsPurged != 2 || count(t, st, "SELECT count(*) FROM login_session WHERE device IN ('c', 'd')") != 2 {
		t.Errorf("purged %d sessions, want a and b", rep.SessionsPurged)
	}
	if count(t, st, "SELECT count(*) FROM push_subscription WHERE login_session_id IS NULL") != 1 {
		t.Error("the push subscription kept a link to a purged session")
	}
}

func TestRetainDetail(t *testing.T) {
	st := openTest(t)
	ctx := context.Background()
	exec(t, st, "INSERT INTO camera (key, name, room, status, stream, created_at) VALUES ('cam1', 'Cam 1', 'Room 1', 'active', 'cam1', 0)")
	exec(t, st, "INSERT INTO user (username, display_name, password_hash, created_at, password_changed_at) VALUES ('a', 'A', 'x', 0, 0)")
	exec(t, st, "INSERT INTO health_sample (at) VALUES (?), (?)", ago(91*day), ago(89*day))
	exec(t, st, "INSERT INTO system_event (at, kind) VALUES (?, 'x'), (?, 'x')", ago(91*day), ago(89*day))
	exec(t, st, `INSERT INTO event (camera_id, frigate_id, source, label, started_at, ended_at) VALUES
		(1, 'old', 'object', 'dog', ?, ?), (1, 'newer', 'object', 'dog', ?, ?), (1, 'open', 'object', 'dog', ?, NULL)`,
		ago(100*day), ago(100*day), ago(92*day), ago(92*day), ago(120*day))
	exec(t, st, "INSERT INTO alert (kind, camera_id, event_id, rule, triggered_at, decided_at, label) VALUES ('bark', 1, 1, 'r', ?, ?, 'x')",
		ago(100*day), ago(100*day))
	exec(t, st, "INSERT INTO alert_delivery (alert_id, user_id, status) VALUES (1, 1, 'sent')")

	rep, err := st.Retain(ctx, t0)
	if err != nil {
		t.Fatal(err)
	}
	if count(t, st, "SELECT count(*) FROM health_sample") != 1 || count(t, st, "SELECT count(*) FROM system_event") != 1 {
		t.Error("plain detail older than 90 days was kept, or newer detail deleted")
	}
	if count(t, st, "SELECT count(*) FROM event") != 3 || count(t, st, "SELECT count(*) FROM alert") != 1 {
		t.Error("detail without hourly totals was deleted")
	}
	if rep.RowsDeleted != 2 || rep.DBOverCap || rep.Usage.DBBytes == 0 || rep.Usage.DiskTotal == 0 {
		t.Errorf("report %+v", rep)
	}

	// Hourly totals up to 95 days ago let the detail before them go.
	exec(t, st, "INSERT INTO rollup_hour (hour, metric, value) VALUES (?, 'resting_s', 0)", ago(95*day))
	if _, err := st.Retain(ctx, t0); err != nil {
		t.Fatal(err)
	}
	if n := count(t, st, "SELECT count(*) FROM event WHERE frigate_id IN ('newer', 'open')"); n != 2 ||
		count(t, st, "SELECT count(*) FROM event") != 2 {
		t.Error("want the old event gone, and the newer and the open one kept")
	}
	if count(t, st, "SELECT count(*) FROM alert") != 0 || count(t, st, "SELECT count(*) FROM alert_delivery") != 0 {
		t.Error("the old alert or its delivery was kept")
	}
}

func TestDBCap(t *testing.T) {
	st := openTest(t)
	ctx := context.Background()
	// Ten days of system events, a hundred 1 KB rows a day.
	start := t0.AddDate(0, 0, -10)
	exec(t, st, `WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i + 1 FROM n WHERE i < 999)
		INSERT INTO system_event (at, kind, detail) SELECT ? + (i / 100) * ?, 'x', ? FROM n`,
		start.UnixMilli(), day.Milliseconds(), strings.Repeat("x", 1000))
	used, err := st.usedBytes(ctx)
	if err != nil {
		t.Fatal(err)
	}

	n, over, err := st.enforceDBCap(ctx, used/2, 0)
	if err != nil {
		t.Fatal(err)
	}
	after, _ := st.usedBytes(ctx)
	if over || after > used/2 {
		t.Errorf("over %v, %d bytes used, cap %d", over, after, used/2)
	}
	left := count(t, st, "SELECT count(*) FROM system_event")
	if n == 0 || left == 0 || int64(left)+n != 1000 || left%100 != 0 {
		t.Errorf("deleted %d rows, %d left; want whole days deleted", n, left)
	}
	if count(t, st, "SELECT count(*) FROM system_event WHERE at = ?", start.AddDate(0, 0, 9).UnixMilli()) != 100 {
		t.Error("the newest day was deleted")
	}

	// An ended event without hourly totals can't go, so the cap only warns.
	exec(t, st, "INSERT INTO camera (key, name, room, status, stream, created_at) VALUES ('cam1', 'Cam 1', 'Room 1', 'active', 'cam1', 0)")
	exec(t, st, "INSERT INTO event (camera_id, frigate_id, source, label, started_at, ended_at) VALUES (1, 'e', 'object', 'dog', ?, ?)",
		ago(20*day), ago(20*day))
	if _, over, err = st.enforceDBCap(ctx, 1, 0); err != nil || !over {
		t.Errorf("a cap below the schema: over %v, %v", over, err)
	}
	if count(t, st, "SELECT count(*) FROM system_event") != 0 || count(t, st, "SELECT count(*) FROM event") != 1 {
		t.Error("want every system event gone and the event kept")
	}
	if _, ok, err := st.oldestDeletable(ctx, 0); ok || err != nil {
		t.Errorf("oldestDeletable without totals: %v, %v", ok, err)
	}
	rolled := ago(10 * day)
	if oldest, ok, err := st.oldestDeletable(ctx, rolled); !ok || err != nil || oldest != ago(20*day) {
		t.Errorf("oldestDeletable with totals: %d, %v, %v", oldest, ok, err)
	}
	if _, _, err := st.enforceDBCap(ctx, 1, rolled); err != nil {
		t.Fatal(err)
	}
	if count(t, st, "SELECT count(*) FROM event") != 0 {
		t.Error("a rolled-up event was kept over the cap")
	}
}

func TestDiskUsedPct(t *testing.T) {
	if got := (Usage{DiskTotal: 200, DiskAvail: 50}).DiskUsedPct(); got != 75 {
		t.Errorf("got %v, want 75", got)
	}
	if got := (Usage{}).DiskUsedPct(); got != 0 {
		t.Errorf("an unknown disk: got %v, want 0", got)
	}
}
