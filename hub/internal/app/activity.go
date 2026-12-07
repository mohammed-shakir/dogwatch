package app

import (
	"context"
	"log/slog"
	"time"

	"dogwatch/hub/internal/alert"
	"dogwatch/hub/internal/engine"
	"dogwatch/hub/internal/push"
	"dogwatch/hub/internal/store"
	"dogwatch/hub/internal/web"
)

// inputBuffer holds well over a minute of the engine's inputs from three
// cameras at their busiest.
const inputBuffer = 4096

// activity runs the engine. It adds the inputs ingest decodes, advances the
// engine every second, stores the periods and episodes it makes, and
// publishes the Live view. The engine stays idle until a monitoring session
// starts it. Once run starts, only its goroutine touches the engine.
type activity struct {
	st     *store.Store
	now    func() time.Time
	inputs chan engine.Input
	cmds   chan func(context.Context) // the monitoring switch's, run on the loop
	eng    *engine.Engine
	feed   *liveFeed

	outages outageNotices
	rule    alert.Rule
	alerts  *barkAlerts              // nil: alerts are recorded nowhere
	snap    func(store.SoundEpisode) // takes an episode's snapshot; nil: none

	session int64
	rooms   map[string]string      // each registered camera's room, by key
	pending []store.ActivityChange // not stored yet
	rows    map[int64]int64        // the rows of open periods and episodes, by the engine's ref
	failing bool
}

func newActivity(st *store.Store) *activity {
	a := &activity{st: st, now: time.Now, inputs: make(chan engine.Input, inputBuffer), cmds: make(chan func(context.Context)),
		eng: engine.New(), feed: newLiveFeed(), rows: map[int64]int64{}}
	a.outages.notify = func(push.Message) {}
	a.outages.record = func(at time.Time, text string) {
		if err := st.AddSystemEvent(context.Background(), at, "outage_notice", text); err != nil {
			slog.Error("recording a system event failed", "err", err)
		}
	}
	return a
}

// run first ends what a hub that stopped without ending it left open. When
// ctx ends, it stops the session, if one is running.
func (a *activity) run(ctx context.Context) {
	if err := a.st.CloseOpenActivity(ctx, a.now()); err != nil {
		slog.Error("closing activity left open failed", "err", err)
	}
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			a.outages.end()
			a.rule.Stop()
			a.record(ctx, a.eng.Stop(a.now()))
			cancel()
			return
		case in := <-a.inputs:
			a.eng.Add(in)
			a.heard(ctx, in)
		case cmd := <-a.cmds:
			cmd(ctx)
		case <-t.C:
			a.advance(ctx, a.now())
		}
	}
}

// start begins a session over the cameras named, with the thresholds as they
// are set now. A session already running stops first.
func (a *activity) start(ctx context.Context, at time.Time, session int64, cameras []string) error {
	set, err := a.st.Settings(ctx)
	if err != nil {
		return err
	}
	registry, err := a.st.Cameras(ctx)
	if err != nil {
		return err
	}
	a.outages.end()
	a.record(ctx, a.eng.Stop(at))
	a.session, a.rooms = session, map[string]string{}
	for _, c := range registry {
		a.rooms[c.Key] = c.Room
	}
	a.eng.Start(at, engineSettings(set), cameras)
	a.rule.Start(at, alertSettings(set), cameras)
	a.outages.begin(time.Duration(set.Get("outage_notice_after_s"))*time.Second, a.rooms, nil)
	a.publish()
	return nil
}

func engineSettings(set store.Settings) engine.Settings {
	sec := func(key string) time.Duration { return time.Duration(set.Get(key)) * time.Second }
	return engine.Settings{RestAfter: sec("rest_after_s"), WakeAfter: sec("wake_after_s"),
		HiddenAfter: sec("hidden_after_s"), SoundGap: sec("sound_gap_s")}
}

func alertSettings(set store.Settings) alert.Settings {
	sec := func(key string) time.Duration { return time.Duration(set.Get(key)) * time.Second }
	return alert.Settings{After: sec("bark_alert_s"), Cooldown: sec("bark_cooldown_s"), Gap: sec("sound_gap_s")}
}

// heard gives the alert rule each bark as it arrives: an alert can't wait
// for the engine's reorder window.
func (a *activity) heard(ctx context.Context, in engine.Input) {
	if in.Kind != engine.SoundHeard || in.Sound != engine.Bark {
		return
	}
	d, ok := a.rule.Heard(in.Camera, in.At)
	if !ok || a.alerts == nil {
		return
	}
	room := a.rooms[d.Camera]
	if room == "" {
		room = d.Camera
	}
	a.alerts.raise(ctx, d, room)
}

// advance moves the engine on to now, and tells of outages that have
// lasted long enough. The engine has settled what happened only up to its
// reorder window ago, so a camera back just in time isn't told as missing.
func (a *activity) advance(ctx context.Context, now time.Time) {
	a.record(ctx, a.eng.Advance(now))
	a.outages.check(now.Add(-engine.Lateness))
}

// record stores the engine's changes, with any that failed to store before,
// and publishes the Live view they change.
func (a *activity) record(ctx context.Context, cs []engine.Change) {
	if len(cs) > 0 {
		a.publish()
	}
	for _, c := range cs {
		a.outages.observe(c.At, c)
		ac := store.ActivityChange{Ref: c.Ref, At: c.At, SessionID: a.session, Camera: c.Camera,
			Detections: int64(c.Detections), PeakDBFS: c.PeakDBFS, MeanDBFS: c.MeanDBFS}
		switch c.Kind {
		case engine.PeriodStarted:
			ac.Kind, ac.State = store.PeriodOpened, string(c.State)
		case engine.PeriodEnded:
			ac.Kind = store.PeriodClosed
		case engine.EpisodeStarted:
			ac.Kind, ac.Sound = store.EpisodeOpened, string(c.Sound)
		case engine.EpisodeEnded:
			ac.Kind = store.EpisodeClosed
		case engine.OutageStarted:
			ac.Kind, ac.Cause = store.OutageOpened, string(c.Cause)
		case engine.OutageEnded:
			ac.Kind = store.OutageClosed
		}
		a.pending = append(a.pending, ac)
	}
	if len(a.pending) == 0 {
		return
	}
	err := a.st.WriteActivity(ctx, a.pending, a.rows)
	switch {
	case err != nil && !a.failing:
		slog.Error("recording activity failed", "err", err)
	case err == nil && a.failing:
		slog.Info("recording activity works again")
	}
	a.failing = err != nil
	if err != nil {
		return
	}
	for _, c := range a.pending {
		if id, ok := a.rows[c.Ref]; ok && c.Kind == store.EpisodeOpened && a.snap != nil {
			a.snap(store.SoundEpisode{ID: id, Camera: c.Camera, Kind: c.Sound, Start: c.At})
		}
	}
	a.pending = nil
}

// begin starts the engine when monitoring turns on. The cameras that
// haven't reported in are down from the start.
func (a *activity) begin(ctx context.Context, at time.Time, session int64, cameras, down []string) {
	a.do(ctx, func(ctx context.Context) { a.startWith(ctx, at, session, cameras, down) })
}

func (a *activity) startWith(ctx context.Context, at time.Time, session int64, cameras, down []string) {
	if err := a.start(ctx, at, session, cameras); err != nil {
		slog.Error("starting the activity engine failed", "err", err)
		return
	}
	for _, c := range down {
		a.eng.Add(engine.Input{Kind: engine.Coverage, At: at, Camera: c, Cause: engine.CameraOffline})
	}
	// The turn-on notice named these.
	a.outages.begin(a.outages.after, a.rooms, down)
}

// end stops the engine when someone asks for monitoring off.
func (a *activity) end(ctx context.Context, at time.Time) {
	a.do(ctx, func(ctx context.Context) { a.stopNow(ctx, at) })
}

func (a *activity) stopNow(ctx context.Context, at time.Time) {
	a.outages.end()
	a.rule.Stop()
	a.record(ctx, a.eng.Stop(at))
	a.session = 0
	a.publish()
}

func (a *activity) do(ctx context.Context, cmd func(context.Context)) {
	select {
	case a.cmds <- cmd:
	case <-ctx.Done():
	}
}

// publish shows what the engine knows now; the monitoring switch shows its
// own state.
func (a *activity) publish() {
	l := a.eng.Live()
	a.feed.update(func(v *web.LiveView) {
		v.State, v.Room, v.Since, v.Sounds, v.Down = string(l.State), a.rooms[l.Camera], l.Since, nil, nil
		for _, s := range l.Sounds {
			v.Sounds = append(v.Sounds, web.LiveSound{Sound: string(s.Sound), Room: a.rooms[s.Camera], Since: s.Since})
		}
		for _, c := range l.Down {
			v.Down = append(v.Down, a.rooms[c])
		}
	})
}
