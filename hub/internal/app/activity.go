package app

import (
	"context"
	"log/slog"
	"time"

	"dogwatch/hub/internal/engine"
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
	eng    *engine.Engine
	feed   *liveFeed

	session int64
	rooms   map[string]string      // each registered camera's room, by key
	pending []store.ActivityChange // not stored yet
	rows    map[int64]int64        // the rows of open periods and episodes, by the engine's ref
	failing bool
}

func newActivity(st *store.Store) *activity {
	return &activity{st: st, now: time.Now, inputs: make(chan engine.Input, inputBuffer),
		eng: engine.New(), feed: newLiveFeed(), rows: map[int64]int64{}}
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
			a.record(ctx, a.eng.Stop(a.now()))
			cancel()
			return
		case in := <-a.inputs:
			a.eng.Add(in)
		case <-t.C:
			a.record(ctx, a.eng.Advance(a.now()))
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
	a.record(ctx, a.eng.Stop(at))
	a.session, a.rooms = session, map[string]string{}
	for _, c := range registry {
		a.rooms[c.Key] = c.Room
	}
	a.eng.Start(at, engineSettings(set), cameras)
	a.publish()
	return nil
}

func engineSettings(set store.Settings) engine.Settings {
	sec := func(key string) time.Duration { return time.Duration(set.Get(key)) * time.Second }
	return engine.Settings{RestAfter: sec("rest_after_s"), WakeAfter: sec("wake_after_s"),
		HiddenAfter: sec("hidden_after_s"), SoundGap: sec("sound_gap_s")}
}

// record stores the engine's changes, with any that failed to store before,
// and publishes the Live view they change.
func (a *activity) record(ctx context.Context, cs []engine.Change) {
	if len(cs) > 0 {
		a.publish()
	}
	for _, c := range cs {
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
	if err == nil {
		a.pending = nil
	}
}

func (a *activity) publish() {
	l := a.eng.Live()
	v := web.LiveView{On: l.On, State: string(l.State), Room: a.rooms[l.Camera], Since: l.Since}
	for _, s := range l.Sounds {
		v.Sounds = append(v.Sounds, web.LiveSound{Sound: string(s.Sound), Room: a.rooms[s.Camera], Since: s.Since})
	}
	for _, c := range l.Down {
		v.Down = append(v.Down, a.rooms[c])
	}
	a.feed.publish(v)
}
