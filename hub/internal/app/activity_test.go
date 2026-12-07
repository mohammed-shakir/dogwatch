package app

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	"dogwatch/hub/internal/engine"
	"dogwatch/hub/internal/store"
	"dogwatch/hub/internal/web"
)

func sec(s float64) time.Time { return t0.Add(time.Duration(s * float64(time.Second))) }

// newActivityStore is a store whose registry has the cameras named.
func newActivityStore(t *testing.T, cameras ...string) (*store.Store, string) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	for _, key := range cameras {
		if _, err := st.AddCamera(ctx, t0, store.Camera{Key: key, Name: key, Room: "Room " + key, Stream: key, Status: "active"}); err != nil {
			t.Fatal(err)
		}
	}
	return st, dir
}

// stored is every period and episode, with times in seconds after t0.
func stored(t *testing.T, dir string) []string {
	t.Helper()
	return queryDir(t, dir, fmt.Sprintf(`
		SELECT * FROM (
			SELECT format('%%s %%s %%s %%g-%%s', p.track, p.state, ifnull(c.key, '-'),
				(p.started_at - %[1]d) / 1000.0, iif(p.ended_at IS NULL, 'open', format('%%g', (p.ended_at - %[1]d) / 1000.0)))
			FROM state_period p LEFT JOIN camera c ON c.id = p.camera_id ORDER BY p.id)
		UNION ALL SELECT * FROM (
			SELECT format('%%s %%s %%g-%%g n=%%d', e.kind, c.key,
				(e.started_at - %[1]d) / 1000.0, (e.ended_at - %[1]d) / 1000.0, e.detections)
			FROM sound_episode e JOIN camera c ON c.id = e.camera_id ORDER BY e.id)`, t0.UnixMilli()))
}

// The engine runs with the thresholds in the database, and what it makes is
// stored and shown as it happens.
func TestActivityRecords(t *testing.T) {
	ctx := context.Background()
	st, dir := newActivityStore(t, "cam1", "cam2")
	if err := st.SetSetting(ctx, t0, "rest_after_s", 60, 0); err != nil {
		t.Fatal(err)
	}
	a := newActivity(st)
	if err := a.start(ctx, t0, 0, []string{"cam1", "cam2"}); err != nil {
		t.Fatal(err)
	}
	for _, in := range []engine.Input{
		{Kind: engine.Sighting, At: sec(5), Camera: "cam1", Object: "a", Moving: true},
		{Kind: engine.Sighting, At: sec(20), Camera: "cam1", Object: "a"},
		{Kind: engine.SoundHeard, At: sec(30), Camera: "cam2", Sound: engine.Bark},
		{Kind: engine.SoundHeard, At: sec(31), Camera: "cam2", Sound: engine.Bark},
	} {
		a.eng.Add(in)
	}
	if v := a.feed.Live(); !v.On || v.State != "" {
		t.Errorf("Live view at the start: %+v", v)
	}
	live, _ := a.feed.Subscribe()
	for s := 1.0; s <= 90; s++ {
		a.record(ctx, a.eng.Advance(sec(s)))
		if s == 35 {
			want := web.LiveView{On: true, State: "active", Room: "Room cam1", Since: t0,
				Sounds: []web.LiveSound{{Sound: "bark", Room: "Room cam2", Since: sec(30)}}}
			select {
			case v := <-live:
				if !reflect.DeepEqual(v, want) {
					t.Errorf("Live view at 35 s: %+v, want %+v", v, want)
				}
			default:
				t.Error("no Live view published by 35 s")
			}
		}
	}
	if v := a.feed.Live(); v.State != "resting" || v.Room != "Room cam1" || !v.Since.Equal(sec(20)) || len(v.Sounds) != 0 {
		t.Errorf("Live view at 90 s: %+v", v)
	}
	want := []string{"activity active cam1 0-20", "activity resting cam1 20-open", "bark cam2 30-31 n=2"}
	if got := stored(t, dir); !slices.Equal(got, want) {
		t.Errorf("after 90 s:\n  %q\nwant\n  %q", got, want)
	}

	// Starting a session stops the one running.
	if err := a.start(ctx, sec(100), 0, []string{"cam1"}); err != nil {
		t.Fatal(err)
	}
	want[1] = "activity resting cam1 20-100"
	if got := stored(t, dir); !slices.Equal(got, want) {
		t.Errorf("after a new start:\n  %q\nwant\n  %q", got, want)
	}
}

// A camera going down is stored as an outage and shown on the Live view.
func TestActivityRecordsOutages(t *testing.T) {
	ctx := context.Background()
	st, dir := newActivityStore(t, "cam1", "cam2")
	a := newActivity(st)
	if err := a.start(ctx, t0, 0, []string{"cam1", "cam2"}); err != nil {
		t.Fatal(err)
	}
	a.eng.Add(engine.Input{Kind: engine.Coverage, At: sec(5), Camera: "cam2", Cause: engine.CameraOffline})
	a.record(ctx, a.eng.Advance(sec(10)))
	if v := a.feed.Live(); !slices.Equal(v.Down, []string{"Room cam2"}) || v.State != "no_data" {
		t.Errorf("Live view with cam2 down: %+v", v)
	}
	a.eng.Add(engine.Input{Kind: engine.Coverage, At: sec(20), Camera: "cam2"})
	a.eng.Add(engine.Input{Kind: engine.Coverage, At: sec(30), Cause: engine.FrigateDown})
	a.record(ctx, a.eng.Advance(sec(40)))
	if v := a.feed.Live(); !slices.Equal(v.Down, []string{"Room cam1", "Room cam2"}) {
		t.Errorf("Live view with Frigate down: %+v", v)
	}
	want := []string{"cam2 offline 5-20", "cam1 frigate_down 30-open", "cam2 frigate_down 30-open"}
	got := queryDir(t, dir, fmt.Sprintf(`
		SELECT format('%%s %%s %%g-%%s', c.key, o.cause, (o.started_at - %[1]d) / 1000.0,
			iif(o.ended_at IS NULL, 'open', format('%%g', (o.ended_at - %[1]d) / 1000.0)))
		FROM camera_outage o JOIN camera c ON c.id = o.camera_id ORDER BY o.id`, t0.UnixMilli()))
	if !slices.Equal(got, want) {
		t.Errorf("outages:\n  %q\nwant\n  %q", got, want)
	}
}

func TestEngineSettings(t *testing.T) {
	got := engineSettings(store.Settings{"rest_after_s": 1, "wake_after_s": 2, "hidden_after_s": 3, "sound_gap_s": 4})
	if want := (engine.Settings{RestAfter: time.Second, WakeAfter: 2 * time.Second, HiddenAfter: 3 * time.Second, SoundGap: 4 * time.Second}); got != want {
		t.Errorf("%+v, want %+v", got, want)
	}
}

// Changes that fail to store are kept and stored with the next ones.
func TestActivityRetries(t *testing.T) {
	ctx := context.Background()
	st, dir := newActivityStore(t, "cam1")
	a := newActivity(st)
	if err := a.start(ctx, t0, 0, []string{"cam1", "cam2"}); err != nil {
		t.Fatal(err)
	}
	a.eng.Add(engine.Input{Kind: engine.SoundHeard, At: sec(1), Camera: "cam2", Sound: engine.Howl})
	for s := 1.0; s <= 40; s++ {
		a.record(ctx, a.eng.Advance(sec(s)))
	}
	// cam2 isn't in the registry, so its episode can't be stored, nor
	// anything after it.
	if got := stored(t, dir); len(got) != 0 || !a.failing || len(a.pending) != 3 {
		t.Fatalf("stored %q, failing %v, %d pending", got, a.failing, len(a.pending))
	}
	if _, err := st.AddCamera(ctx, t0, store.Camera{Key: "cam2", Name: "c", Room: "r", Stream: "cam2", Status: "active"}); err != nil {
		t.Fatal(err)
	}
	a.record(ctx, a.eng.Advance(sec(41)))
	want := []string{"activity not_visible - 0-open", "howl cam2 1-1 n=1"}
	if got := stored(t, dir); !slices.Equal(got, want) || a.failing || len(a.pending) != 0 {
		t.Errorf("stored %q, failing %v, %d pending; want %q", got, a.failing, len(a.pending), want)
	}
}

// Without a session the engine is idle: inputs are dropped and nothing is
// stored. At start, run ends what a crash left open; at shutdown, it stops
// the session running.
func TestActivityRun(t *testing.T) {
	ctx := context.Background()
	st, dir := newActivityStore(t, "cam1")
	if err := st.WriteActivity(ctx, []store.ActivityChange{
		{Kind: store.PeriodOpened, Ref: 1, At: sec(-50), State: "active", Camera: "cam1"},
	}, map[int64]int64{}); err != nil {
		t.Fatal(err)
	}
	if err := st.AddHealthSamples(ctx, []store.HealthSample{{At: sec(-20)}}); err != nil {
		t.Fatal(err)
	}
	sighting := engine.Input{Kind: engine.Sighting, At: sec(205), Camera: "cam1", Object: "a", Moving: true}
	runUntilStopped := func(a *activity) {
		t.Helper()
		ctx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			a.run(ctx)
			close(done)
		}()
		a.inputs <- sighting
		for len(a.inputs) > 0 {
			time.Sleep(time.Millisecond)
		}
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("run did not return after the context was cancelled")
		}
	}

	idle := newActivity(st)
	idle.now = func() time.Time { return sec(100) }
	runUntilStopped(idle)
	if got, want := stored(t, dir), []string{"activity active cam1 -50--20"}; !slices.Equal(got, want) {
		t.Errorf("idle: %q, want %q", got, want)
	}

	a := newActivity(st)
	a.now = func() time.Time { return sec(300) }
	if err := a.start(ctx, sec(200), 0, []string{"cam1"}); err != nil {
		t.Fatal(err)
	}
	runUntilStopped(a)
	if got, want := stored(t, dir), []string{"activity active cam1 -50--20", "activity active cam1 200-300"}; !slices.Equal(got, want) {
		t.Errorf("session: %q, want %q", got, want)
	}
}
