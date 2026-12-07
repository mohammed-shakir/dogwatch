package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"dogwatch/hub/internal/frigate"
	"dogwatch/hub/internal/ingest"
	"dogwatch/hub/internal/store"
	"dogwatch/hub/internal/web"
)

// monitorHarness is a monitor on a fake host, with a registry of cam1
// (active), cam2 (planned), and cam3 (active), and an ingest state the test
// sets.
type monitorHarness struct {
	*monitor
	dir   string
	state ingest.State
	at    time.Time
}

func newMonitorHarness(t *testing.T, fr *frigate.Client) *monitorHarness {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	for _, c := range [][2]string{{"cam1", "active"}, {"cam2", "planned"}, {"cam3", "active"}} {
		if _, err := st.AddCamera(ctx, t0, store.Camera{Key: c[0], Name: "Name " + c[0], Room: "Room " + c[0], Stream: c[0], Status: c[1]}); err != nil {
			t.Fatal(err)
		}
	}
	w := newFrigateWatch(st, fr)
	w.refresh(ctx)
	h := &monitorHarness{dir: dir, at: t0}
	h.monitor = newMonitor(st, func() ingest.State { return h.state }, w, Site{})
	h.monitor.now = func() time.Time { return h.at }
	h.host = *fakeHost(t)
	return h
}

func (h *monitorHarness) query(t *testing.T, q string, args ...any) []string {
	t.Helper()
	return queryDir(t, h.dir, q, args...)
}

// queryDir reads the store in dir as text, a row per string.
func queryDir(t *testing.T, dir, q string, args ...any) []string {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "hub.db")+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query(q, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	return out
}

func TestMonitorSamples(t *testing.T) {
	h := newMonitorHarness(t, nil)
	ctx := context.Background()
	h.state = ingest.State{
		Stats:   &frigate.Stats{Cameras: map[string]frigate.CameraStats{"cam1": {CameraFPS: 5, DetectionFPS: 0.5, SkippedFPS: 0.25}}},
		StatsAt: t0,
		Cameras: map[string]map[string]string{
			// Monitoring off disables detection while recording stays on.
			"cam1": {"audio": "disabled", "detect": "disabled", "record": "online"},
			"cam3": {"record": "offline"},
		},
		Dropped:       5,
		InputsDropped: 3,
	}
	h.run0(ctx)
	h.at = t0.Add(time.Minute)
	h.host.write(t, "proc", "stat", "cpu  600 0 200 1000 200 0 0 0 0 0\n") // 1000 ticks, 400 idle
	h.tick(ctx)

	host := h.query(t, `SELECT format('%.0f %.2f %d', cpu_pct, temp_c, mem_avail_mb) FROM health_sample
		WHERE camera_id IS NULL AND disk_free_mb > 0 AND db_mb >= 0 AND raw_mb >= 0`)
	cams := h.query(t, `SELECT format('%s %s %s', c.key, coalesce(s.status, '-'), coalesce(s.camera_fps || '/' || s.detect_fps || '/' || s.skipped_fps, '-'))
		FROM health_sample s JOIN camera c ON c.id = s.camera_id ORDER BY c.key`)
	if !slices.Equal(host, []string{"60 52.15 2048"}) {
		t.Errorf("host rows: %q", host)
	}
	if want := []string{"cam1 disabled 5.0/0.5/0.25", "cam3 offline -"}; !slices.Equal(cams, want) {
		t.Errorf("camera rows: %q, want %q", cams, want)
	}
	if ev := h.query(t, "SELECT detail FROM system_event WHERE kind LIKE '%dropped' ORDER BY id"); !slices.Equal(ev, []string{"5 messages", "3 engine inputs"}) {
		t.Errorf("dropped events: %q", ev)
	}

	// Stale stats leave the frame rates empty; no new drops, no new event.
	h.at = t0.Add(5 * time.Minute)
	h.tick(ctx)
	if n := h.query(t, "SELECT count(*) FROM health_sample WHERE camera_fps IS NOT NULL"); n[0] != "1" {
		t.Errorf("%s rows with frame rates, want only the first minute's", n[0])
	}
	if n := h.query(t, "SELECT count(*) FROM system_event WHERE kind = 'raw_dropped'"); n[0] != "1" {
		t.Errorf("%s dropped events after no new drops", n[0])
	}
	h.state.Dropped = 7
	h.tick(ctx)
	if ev := h.query(t, "SELECT detail FROM system_event WHERE kind = 'raw_dropped' ORDER BY id"); !slices.Equal(ev, []string{"5 messages", "2 messages"}) {
		t.Errorf("dropped events: %q", ev)
	}
}

// run0 is what run does before its first minute.
func (h *monitorHarness) run0(ctx context.Context) { h.observe(ctx, h.at) }

func rowsByLabel(rows []web.HealthRow) map[string]web.HealthRow {
	m := map[string]web.HealthRow{}
	for _, r := range rows {
		m[r.Label] = r
	}
	return m
}

func TestHealthReport(t *testing.T) {
	// Frigate has cam1, which turns off, and cam4, which the registry lacks.
	cfg := `{"profiles":{"off":{"friendly_name":"Off"}},"cameras":{
		"cam1":{"audio":{"enabled":true,"listen":["bark"]},"mqtt":{"enabled":false},"zones":{},"profiles":{"off":{"enabled":false}}},
		"cam4":{"audio":{"enabled":true,"listen":["bark"]},"mqtt":{"enabled":false},"zones":{},"profiles":{"off":{"enabled":false}}}}}`
	fr, _ := fakeFrigate(t, cfg)
	h := newMonitorHarness(t, fr)
	ctx := context.Background()
	stats := &frigate.Stats{Cameras: map[string]frigate.CameraStats{"cam1": {CameraFPS: 5}}}
	stats.Service.Version = "0.18.3-x"
	h.state = ingest.State{
		Broker: true, BrokerSince: t0, Frigate: "online", FrigateSince: t0, Profile: "none",
		Stats: stats, StatsAt: t0,
		Cameras: map[string]map[string]string{
			"cam1": {"detect": "online", "record": "online"},
			"cam3": {"detect": "online", "record": "offline"},
		},
	}
	h.run0(ctx)
	r := h.report(ctx)

	svc := rowsByLabel(r.Services)
	for label, want := range map[string]struct {
		has string
		bad bool
	}{
		"Broker":            {"connected since", false},
		"Frigate":           {"online since", false},
		"Frigate's profile": {"none", false},
		"Frigate's config":  {"read", false},
		"Recording":         {"working", false},
	} {
		if got := svc[label]; !strings.Contains(got.Value, want.has) || got.Bad != want.bad {
			t.Errorf("%s: %+v, want %q bad=%v", label, got, want.has, want.bad)
		}
	}
	if !strings.Contains(svc["Frigate"].Value, "0.18.3-x") {
		t.Errorf("Frigate's version missing: %q", svc["Frigate"].Value)
	}

	cams := rowsByLabel(r.Cameras)
	if len(r.Cameras) != 4 {
		t.Errorf("camera rows: %+v", r.Cameras)
	}
	for label, bad := range map[string]bool{"Name cam1 (cam1)": false, "Name cam2 (cam2)": false, "Name cam3 (cam3)": true, "cam4": true} {
		if got, ok := cams[label]; !ok || got.Bad != bad {
			t.Errorf("%s: %+v, want bad=%v", label, got, bad)
		}
	}
	if v := cams["Name cam1 (cam1)"].Value; !strings.Contains(v, "detect online") || !strings.Contains(v, "5.0 fps") {
		t.Errorf("cam1: %q", v)
	}

	pi := rowsByLabel(r.Pi)
	for _, label := range []string{"Temperature", "Memory available", "Encrypted container", "Database", "Raw messages", "Last backup", "Certificate"} {
		if _, ok := pi[label]; !ok {
			t.Errorf("no %s row in %+v", label, r.Pi)
		}
	}
	if !pi["Last backup"].Bad || !pi["Certificate"].Bad || pi["Temperature"].Bad {
		t.Errorf("Pi rows: %+v", r.Pi)
	}

	// A backup from yesterday is fine; one from the day before means last
	// night's is missing.
	if _, err := h.st.Backup(ctx, t0); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		after time.Duration
		bad   bool
	}{{0, false}, {24 * time.Hour, false}, {48 * time.Hour, true}} {
		h.at = t0.Add(c.after)
		if got := rowsByLabel(h.report(ctx).Pi)["Last backup"]; got.Bad != c.bad || got.Value == "none yet" {
			t.Errorf("last backup %v later: %+v", c.after, got)
		}
	}
	h.at = t0

	// The registry and Frigate disagree about cam3 and cam4.
	want := []string{
		"Camera cam4 is in Frigate but not active in the registry.",
		"Camera cam3 is active in the registry but not in Frigate.",
	}
	if !slices.Equal(r.Warnings, want) {
		t.Errorf("warnings: %q, want %q", r.Warnings, want)
	}

	// With recording off and Frigate silent.
	h.monitor.state = nil
	r = h.report(ctx)
	svc = rowsByLabel(r.Services)
	if !svc["Broker"].Bad || !svc["Frigate"].Bad || svc["Frigate"].Value != "not heard from" {
		t.Errorf("recording off: %+v", r.Services)
	}
	if _, ok := svc["Recording"]; ok {
		t.Errorf("a recording row while recording is off: %+v", r.Services)
	}
}

func TestConfigWarnings(t *testing.T) {
	active := []store.Camera{{Key: "cam1", Status: "active"}, {Key: "cam2", Status: "planned"}}
	parse := func(s string) *frigate.Config {
		var c frigate.Config
		if err := json.Unmarshal([]byte(s), &c); err != nil {
			t.Fatal(err)
		}
		return &c
	}
	good := `{"audio":{"listen":["bark"]},"mqtt":{"enabled":false},"profiles":{"off":{"enabled":false}}}`
	for _, c := range []struct {
		name, cfg string
		want      []string
	}{
		{"all well", `{"profiles":{"off":{}},"cameras":{"cam1":` + good + `}}`, nil},
		{"no off profile", `{"profiles":{},"cameras":{"cam1":` + good + `}}`,
			[]string{`Frigate has no "off" profile, so monitoring can't be turned off.`}},
		{"camera stays on", `{"profiles":{"off":{}},"cameras":{"cam1":{"profiles":{}}}}`,
			[]string{`Camera cam1 doesn't turn off in the "off" profile.`}},
		{"camera enabled in off", `{"profiles":{"off":{}},"cameras":{"cam1":{"profiles":{"off":{"enabled":true}}}}}`,
			[]string{`Camera cam1 doesn't turn off in the "off" profile.`}},
		{"speech and snapshots", `{"profiles":{"off":{}},"cameras":{"cam1":{"audio":{"listen":["bark","speech","yell"]},"mqtt":{"enabled":true},"profiles":{"off":{"enabled":false}}}}}`,
			[]string{"Camera cam1 listens for speech.", "Camera cam1 listens for yell.", "Camera cam1 sends snapshot images over MQTT."}},
		{"zone named like a camera", `{"profiles":{"off":{}},"cameras":{"cam1":{"zones":{"cam2":{}},"profiles":{"off":{"enabled":false}}}}}`,
			[]string{"Zone cam2 on camera cam1 has a camera's name."}},
		{"planned camera in Frigate", `{"profiles":{"off":{}},"cameras":{"cam1":` + good + `,"cam2":` + good + `}}`,
			[]string{"Camera cam2 is in Frigate but not active in the registry."}},
	} {
		if got := configWarnings(active, parse(c.cfg)); !slices.Equal(got, c.want) {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	if got := configWarnings(active, nil); got != nil {
		t.Errorf("without a config: %q", got)
	}
}

// Where the detect input also records, Frigate's record status means
// nothing: the camera records with detect. The audio status shows.
func TestHealthRecordsWithDetect(t *testing.T) {
	cfg := `{"profiles":{"off":{"friendly_name":"Off"}},"cameras":{
		"cam1":{"ffmpeg":{"inputs":[{"roles":["detect","record","audio"]}]},"audio":{"enabled":true,"listen":["bark"]},"profiles":{"off":{"enabled":false}}},
		"cam4":{"ffmpeg":{"inputs":[{"roles":["detect","audio"]},{"roles":["record"]}]},"audio":{"enabled":true,"listen":["bark"]},"profiles":{"off":{"enabled":false}}},
		"cam3":{"ffmpeg":{"inputs":[{"roles":["detect","record"]}]},"profiles":{"off":{"enabled":false}}}}}`
	fr, _ := fakeFrigate(t, cfg)
	h := newMonitorHarness(t, fr)
	ctx := context.Background()
	h.state = ingest.State{Broker: true, BrokerSince: t0, Frigate: "online", FrigateSince: t0, Profile: "none",
		Cameras: map[string]map[string]string{
			"cam1": {"detect": "online", "record": "disabled", "audio": "online"},
			"cam4": {"detect": "online", "record": "disabled", "audio": "online"},
			"cam3": {"record": "disabled"},
		},
	}
	h.run0(ctx)
	cams := rowsByLabel(h.report(ctx).Cameras)
	for label, want := range map[string]struct {
		value string
		bad   bool
	}{
		"Name cam1 (cam1)": {"Room cam1 · active: audio online, detect online, records with detect", false},
		"cam4":             {"in Frigate, not in the registry: audio online, detect online, record disabled", true},
		"Name cam3 (cam3)": {"Room cam3 · active: no status from Frigate", true},
	} {
		if got := cams[label]; got.Value != want.value || got.Bad != want.bad {
			t.Errorf("%s: %+v, want %q bad=%v", label, got, want.value, want.bad)
		}
	}
}
