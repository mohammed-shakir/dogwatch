package ingest

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"dogwatch/hub/internal/frigate"
	"dogwatch/hub/internal/store"
)

var t0 = time.Date(2000, 1, 3, 12, 0, 0, 0, time.UTC)

// clock moves on a millisecond each time it is read.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(time.Millisecond)
	return c.t
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !cond(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func openStore(t *testing.T) (*store.Store, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st, dir
}

// start runs in until the test ends.
func start(t *testing.T, in *Ingest) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { in.Run(ctx); close(done) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("Run didn't return after its context ended")
		}
	})
}

type rawRow struct {
	camera   string
	retained bool
	payload  string
}

// rawRows reads the day's raw file, by topic.
func rawRows(t *testing.T, dir string) map[string][]rawRow {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(dir, "raw", "*.db"))
	rows := map[string][]rawRow{}
	for _, f := range files {
		store.ReadRawMessages(context.Background(), f, func(m store.RawMessage) error {
			rows[m.Topic] = append(rows[m.Topic], rawRow{m.Camera, m.Retained, string(m.Payload)})
			return nil
		})
	}
	return rows
}

func query(t *testing.T, path, q string, args ...any) int {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(q, args...).Scan(&n); err != nil {
		return -1
	}
	return n
}

func TestIngest(t *testing.T) {
	b := newFakeBroker(t, "hub", "secret")
	b.send("frigate/available", []byte("online"), true)
	b.send("frigate/profile/state", []byte("none"), true)
	st, dir := openStore(t)
	var online atomic.Int32
	in := New(Options{
		Store:           st,
		Broker:          Broker{URL: b.url(), User: "hub", Password: "secret"},
		Now:             (&clock{t: t0}).now,
		FlushEvery:      20 * time.Millisecond,
		Retry:           20 * time.Millisecond,
		OnFrigateOnline: func() { online.Add(1) },
	})
	in.SetSorter(frigate.NewSorter([]string{"cam1", "cam2"}, map[string]string{"door1": "cam1"}))
	if err := in.SetProfile("off"); err == nil {
		t.Error("a command sent before the hub connected")
	}
	start(t, in)

	published := func(topic string) int {
		_, _, p := b.snapshot()
		n := 0
		for _, x := range p {
			if x == topic {
				n++
			}
		}
		return n
	}
	waitFor(t, "the onConnect request", func() bool { return published("frigate/onConnect") == 1 })
	if err := in.SetProfile("off"); err != nil {
		t.Errorf("command: %v", err)
	}
	waitFor(t, "the command", func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		i := slices.Index(b.published, "frigate/profile/set")
		return i >= 0 && b.payloads[i] == "off"
	})

	events := `{"type":"new","before":{"camera":"cam2","label":"dog"},"after":{"camera":"cam2","label":"dog"}}`
	stats := `{"cameras":{"cam1":{"camera_fps":5.1,"detection_fps":0.4,"skipped_fps":0}},"service":{"uptime":60,"version":"0.18.3-x"}}`
	for _, m := range [][2]string{
		{"frigate/cam1/dog", "1"},
		{"frigate/cam1/dog/snapshot", "\xff\xd8\xff\xe0"},
		{"frigate/cam1/audio/dBFS", "-45.26"},
		{"frigate/cam1/audio/rms", "123.4"},
		{"frigate/events", events},
		{"frigate/door1/dog", "1"},
		{"frigate/stats", stats},
		{"frigate/cam1/status/detect", "online"},
		{"frigate/cam3/status/audio", "offline"}, // a camera not in the sorter yet
		{"frigate/camera_activity", `{"cam1":{},"cam2":{}}`},
	} {
		b.send(m[0], []byte(m[1]), false)
	}

	var rows map[string][]rawRow
	waitFor(t, "the raw messages", func() bool { rows = rawRows(t, dir); return len(rows) == 8 })
	want := map[string]rawRow{
		"frigate/available":          {"", true, "online"},
		"frigate/profile/state":      {"", true, "none"},
		"frigate/cam1/dog":           {"cam1", false, "1"},
		"frigate/events":             {"cam2", false, events},
		"frigate/door1/dog":          {"cam1", false, "1"},
		"frigate/cam1/status/detect": {"cam1", false, "online"},
		"frigate/cam3/status/audio":  {"cam3", false, "offline"},
		"frigate/camera_activity":    {"", false, `{"cam1":{},"cam2":{}}`},
	}
	for topic, w := range want {
		if got := rows[topic]; len(got) != 1 || got[0] != w {
			t.Errorf("%s: %+v, want %+v", topic, got, w)
		}
	}
	day, _ := filepath.Glob(filepath.Join(dir, "raw", "*.db"))
	if n := query(t, day[0], "SELECT count(*) FROM audio_level WHERE camera = 'cam1' AND dbfs = -453"); n != 1 {
		t.Errorf("%d loudness rows for cam1 at -45.3 dB", n)
	}

	s := in.State()
	if !s.Broker || s.BrokerError != "" || s.Frigate != "online" || s.Profile != "none" {
		t.Errorf("state: %+v", s)
	}
	if s.Stats == nil || s.Stats.Cameras["cam1"].CameraFPS != 5.1 || s.Stats.Service.Version != "0.18.3-x" || s.StatsAt.IsZero() {
		t.Errorf("stats: %+v", s.Stats)
	}
	if s.Cameras["cam1"]["detect"] != "online" || s.Cameras["cam3"]["audio"] != "offline" {
		t.Errorf("camera statuses: %v", s.Cameras)
	}
	if online.Load() != 1 {
		t.Errorf("Frigate came online %d times, want 1", online.Load())
	}

	// The retained values at the start aren't changes; live ones are.
	hub := filepath.Join(dir, "hub.db")
	if n := query(t, hub, "SELECT count(*) FROM system_event"); n != 0 {
		t.Errorf("%d system events before any change", n)
	}
	b.send("frigate/available", []byte("offline"), false)
	b.send("frigate/available", []byte("online"), false)
	waitFor(t, "Frigate's changes", func() bool {
		return query(t, hub, "SELECT count(*) FROM system_event WHERE kind = 'frigate' AND detail IN ('offline', 'online')") == 2
	})
	if s := in.State(); len(s.Cameras) != 0 {
		t.Errorf("camera statuses outlived Frigate: %v", s.Cameras)
	}
	if online.Load() != 2 {
		t.Errorf("Frigate came online %d times, want 2", online.Load())
	}

	// A broker restart: the hub reconnects, subscribes again, and asks Frigate
	// to republish its state.
	b.drop()
	waitFor(t, "the second onConnect request", func() bool { return published("frigate/onConnect") == 2 })
	waitFor(t, "the broker events", func() bool {
		return query(t, hub, "SELECT count(*) FROM system_event WHERE kind IN ('mqtt_lost', 'mqtt_connected')") == 2
	})
	if connects, _, _ := b.snapshot(); connects != 2 {
		t.Errorf("%d logins, want 2", connects)
	}
	b.send("frigate/cam2/dog", []byte("0"), false)
	waitFor(t, "a message after the restart", func() bool { return len(rawRows(t, dir)["frigate/cam2/dog"]) == 1 })
	if s := in.State(); !s.Broker || s.Dropped != 0 {
		t.Errorf("after the restart: %+v", s)
	}
}

func TestWrongPassword(t *testing.T) {
	b := newFakeBroker(t, "hub", "secret")
	st, _ := openStore(t)
	in := New(Options{Store: st, Broker: Broker{URL: b.url(), User: "hub", Password: "wrong"}, Retry: 20 * time.Millisecond})
	start(t, in)
	waitFor(t, "two refused logins", func() bool { _, refused, _ := b.snapshot(); return refused >= 2 })
	waitFor(t, "the reason", func() bool { return strings.Contains(strings.ToLower(in.State().BrokerError), "authori") })
	if s := in.State(); s.Broker {
		t.Errorf("connected with a wrong password: %+v", s)
	}
}

type message struct{ topic string }

func (m message) Duplicate() bool   { return false }
func (m message) Qos() byte         { return 0 }
func (m message) Retained() bool    { return false }
func (m message) Topic() string     { return m.topic }
func (m message) MessageID() uint16 { return 0 }
func (m message) Payload() []byte   { return []byte("1") }
func (m message) Ack()              {}

func TestDropsWhenRecordingStalls(t *testing.T) {
	st, dir := openStore(t)
	in := New(Options{Store: st, Buffer: 2, Now: (&clock{t: t0}).now})
	for range 5 {
		in.receive(nil, message{"frigate/cam1/dog"})
	}
	if n := in.State().Dropped; n != 3 {
		t.Errorf("%d dropped with room for 2 of 5, want 3", n)
	}

	// A batch that can't be written is counted as dropped, once.
	ctx := context.Background()
	var b batch
	in.handle(<-in.in, &b)
	raw := filepath.Join(dir, "raw")
	os.Chmod(raw, 0o500)
	in.flush(ctx, &b)
	if s := in.State(); s.WriteError == "" || s.Dropped != 4 {
		t.Errorf("after a failed write: %+v", s)
	}
	os.Chmod(raw, 0o700)
	in.handle(<-in.in, &b)
	in.flush(ctx, &b)
	if s := in.State(); s.WriteError != "" || s.Dropped != 4 || len(rawRows(t, dir)["frigate/cam1/dog"]) != 1 {
		t.Errorf("after recovering: %+v", s)
	}
	if len(b.msgs) != 0 {
		t.Error("the batch wasn't emptied")
	}
}
