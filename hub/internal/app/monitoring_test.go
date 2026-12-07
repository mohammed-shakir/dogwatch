package app

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"dogwatch/hub/internal/frigate"
	"dogwatch/hub/internal/ingest"
	"dogwatch/hub/internal/push"
	"dogwatch/hub/internal/store"
	"dogwatch/hub/internal/web"
)

// frigateFake reports what the switch reads, and can act on commands the way
// Frigate does: the profile first, then each camera.
type frigateFake struct {
	mu      sync.Mutex
	state   ingest.State
	cfg     *frigate.Config
	streams []string // connected
	sent    []string
	react   func(profile string)
	timers  []*time.Timer // what Frigate is still doing for the last command
	hold    chan struct{} // while set, reading the state waits, as a slow check would
}

func (f *frigateFake) SetProfile(p string) error {
	f.mu.Lock()
	if !f.state.Broker {
		f.mu.Unlock()
		return errors.New("not connected")
	}
	f.sent = append(f.sent, fmt.Sprintf("%s %s", since0(), p))
	react := f.react
	f.mu.Unlock()
	if react != nil {
		react(p)
	}
	return nil
}

func (f *frigateFake) State() ingest.State {
	f.mu.Lock()
	if h := f.hold; h != nil {
		f.mu.Unlock()
		<-h
		f.mu.Lock()
	}
	defer f.mu.Unlock()
	s := f.state
	s.Cameras = map[string]map[string]string{}
	for c, roles := range f.state.Cameras {
		s.Cameras[c] = maps.Clone(roles)
	}
	return s
}

func (f *frigateFake) Config(context.Context) (*frigate.Config, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.cfg == nil {
		return nil, errors.New("no answer")
	}
	return f.cfg, nil
}

func (f *frigateFake) ConnectedStreams(context.Context) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.streams), nil
}

func (f *frigateFake) set(change func(s *ingest.State)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	change(&f.state)
}

// connect sets the go2rtc streams that hold a connection.
func (f *frigateFake) connect(streams ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.streams = streams
}

func (f *frigateFake) commands() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.sent)
}

// running sets the profile and every camera's detect status as Frigate
// reports them.
func running(s *ingest.State, profile, status string, cams ...string) {
	s.Profile = profile
	for _, c := range cams {
		if s.Cameras[c] == nil {
			s.Cameras[c] = map[string]string{}
		}
		s.Cameras[c]["detect"] = status
	}
}

// obeys makes Frigate switch the profile half a second after a command and
// the cameras named two seconds later. A new command replaces what is left
// of the last.
func (f *frigateFake) obeys(cams ...string) {
	f.react = func(p string) {
		status := "disabled"
		if p == "none" {
			status = "online"
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, t := range f.timers {
			t.Stop()
		}
		f.timers = []*time.Timer{
			time.AfterFunc(500*time.Millisecond, func() { f.set(func(s *ingest.State) { s.Profile = p }) }),
			time.AfterFunc(2500*time.Millisecond, func() { f.set(func(s *ingest.State) { running(s, p, status, cams...) }) }),
		}
	}
}

// offConfig is Frigate's config with every camera named in the "off" profile.
func offConfig(cams ...string) *frigate.Config {
	cfg := &frigate.Config{Cameras: map[string]frigate.CameraConfig{}}
	cfg.Profiles = map[string]struct {
		FriendlyName string `json:"friendly_name"`
	}{"off": {FriendlyName: "Off"}}
	off := false
	for _, c := range cams {
		var cc frigate.CameraConfig
		cc.Profiles = map[string]struct {
			Enabled *bool `json:"enabled"`
		}{"off": {Enabled: &off}}
		cfg.Cameras[c] = cc
	}
	return cfg
}

type fakeEngine struct {
	mu    sync.Mutex
	calls []string
}

func (e *fakeEngine) begin(_ context.Context, at time.Time, session int64, cameras, down []string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls = append(e.calls, fmt.Sprintf("begin %s session %d %v down %v", secs(at), session, cameras, down))
}

func (e *fakeEngine) end(_ context.Context, at time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls = append(e.calls, "end "+secs(at))
}

func (e *fakeEngine) log() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.calls)
}

// A bubble's clock starts at midnight UTC, 1 January 2000.
var bubbleStart = time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)

func secs(t time.Time) string { return fmt.Sprintf("%gs", t.Sub(bubbleStart).Seconds()) }
func since0() string          { return secs(time.Now()) }

type switchTest struct {
	t      *testing.T
	st     *store.Store
	dir    string
	alice  int64
	fr     *frigateFake
	eng    *fakeEngine
	mu     sync.Mutex
	notes  []string
	m      *monitoring
	feed   *liveFeed
	views  *viewers // nil: no live video
	cancel func()
}

// newSwitchTest has the cameras active in the registry and a Frigate that is
// up with monitoring off.
func newSwitchTest(t *testing.T, cams ...string) *switchTest {
	st, dir := newActivityStore(t, cams...)
	alice, err := st.CreateUser(context.Background(), bubbleStart, "alice", "Alice", "not a hash")
	if err != nil {
		t.Fatal(err)
	}
	fr := &frigateFake{cfg: offConfig(cams...), state: ingest.State{Broker: true, Frigate: "online", Profile: "off",
		Cameras: map[string]map[string]string{}}}
	return &switchTest{t: t, st: st, dir: dir, alice: alice, fr: fr, eng: &fakeEngine{}}
}

// start runs a hub's switch until stop.
func (s *switchTest) start() {
	s.feed = newLiveFeed()
	s.m = newMonitoring(s.st, s.fr, s.eng, func(m push.Message) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.notes = append(s.notes, since0()+" "+m.Body)
	}, s.feed)
	s.m.viewers = s.views
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.m.run(ctx); close(done) }()
	s.cancel = func() { cancel(); <-done }
	synctest.Wait()
}

func (s *switchTest) stop() { s.cancel() }

func (s *switchTest) request(on bool) error {
	err := s.m.Request(context.Background(), s.alice, on)
	synctest.Wait()
	return err
}

func (s *switchTest) wait(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

func (s *switchTest) state() string {
	v := s.feed.Live()
	if v.Problem != "" {
		return v.Monitoring + ": " + v.Problem
	}
	return v.Monitoring
}

func (s *switchTest) notices() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.notes)
}

// sessions lists each session: who started it, then requested, started,
// end requested, and ended, in seconds, and why it ended.
func (s *switchTest) sessions() []string {
	return queryDir(s.t, s.dir, fmt.Sprintf(`
		SELECT format('%%d %%s %%s %%s %%s %%s %%s', id, ifnull(started_by, 'hub'), %[1]s, %[2]s, %[3]s, %[4]s, ifnull(end_reason, '-'))
		FROM monitoring_session ORDER BY id`,
		secCol("requested_at"), secCol("started_at"), secCol("end_requested_at"), secCol("ended_at")))
}

func secCol(col string) string {
	return fmt.Sprintf("iif(%[1]s IS NULL, '-', format('%%gs', (%[1]s - %[2]d) / 1000.0))", col, bubbleStart.UnixMilli())
}

func (s *switchTest) check(what string, got, want []string) {
	s.t.Helper()
	if !slices.Equal(got, want) {
		s.t.Errorf("%s:\n  %s\nwant\n  %s", what, strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

func (s *switchTest) checkState(want string) {
	s.t.Helper()
	if got := s.state(); got != want {
		s.t.Errorf("state %q, want %q", got, want)
	}
}

// Turned on and off, with Frigate doing as it is told.
func TestSwitchOnAndOff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSwitchTest(t, "cam1", "cam2")
		s.fr.obeys("cam1", "cam2")
		s.start()
		defer s.stop()
		s.checkState("off")

		if err := s.request(true); err != nil {
			t.Fatal(err)
		}
		s.checkState("turning_on: Waiting for Frigate to switch the cameras on.")
		s.wait(time.Second)
		s.checkState("turning_on: No picture yet from Room cam1 and Room cam2.")
		s.wait(2 * time.Second)
		s.checkState("on")
		if got := s.feed.Live().Cameras; got != nil {
			t.Errorf("a hub without live video offers %v", got)
		}
		if err := s.request(true); err == nil || err.Error() != "Monitoring is already on." {
			t.Errorf("on twice: %v", err)
		}

		s.wait(7 * time.Second)
		if err := s.request(false); err != nil {
			t.Fatal(err)
		}
		s.checkState("turning_off: Waiting for Frigate to switch the cameras off.")
		s.wait(3 * time.Second)
		s.checkState("off")

		s.check("commands", s.fr.commands(), []string{"0s none", "10s off"})
		s.check("engine", s.eng.log(), []string{"begin 3s session 1 [cam1 cam2] down []", "end 10s"})
		s.check("notices", s.notices(), []string{"3s Monitoring is on. Alice turned it on.", "13s Monitoring is off. Alice turned it off."})
		s.check("sessions", s.sessions(), []string{"1 1 0s 3s 10s 13s user"})
		s.check("cameras", queryDir(t, s.dir, "SELECT format('%d %d', camera_id, confirmed_at IS NOT NULL) FROM session_camera"),
			[]string{"1 1", "2 1"})
	})
}

// A camera without pictures when time is up is down from the start.
func TestSwitchPartlyOn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSwitchTest(t, "cam1", "cam2")
		s.fr.obeys("cam1")
		s.start()
		defer s.stop()
		if err := s.request(true); err != nil {
			t.Fatal(err)
		}
		s.wait(59 * time.Second)
		s.checkState("turning_on: No picture yet from Room cam2.")
		s.wait(time.Second)
		s.checkState("on")
		s.check("engine", s.eng.log(), []string{"begin 60s session 1 [cam1 cam2] down [cam2]"})
		s.check("notices", s.notices(), []string{"60s Monitoring is on. Alice turned it on. No picture from Room cam2."})
		s.check("cameras", queryDir(t, s.dir, "SELECT format('%d %d', camera_id, confirmed_at IS NOT NULL) FROM session_camera"),
			[]string{"1 1", "2 0"})
	})
}

// Frigate never answers: the command goes again every 15 s, and after a
// minute the request has failed and monitoring stays off.
func TestSwitchTimesOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSwitchTest(t, "cam1")
		s.start()
		defer s.stop()
		if err := s.request(true); err != nil {
			t.Fatal(err)
		}
		s.wait(61 * time.Second)
		s.checkState("off")
		s.check("commands", s.fr.commands(), []string{"0s none", "15s none", "30s none", "45s none"})
		s.check("engine", s.eng.log(), nil)
		s.check("notices", s.notices(), []string{
			"60s Alice turned monitoring on, but it didn't work. Frigate didn't switch the cameras on. Monitoring stays off."})
		s.check("sessions", s.sessions(), []string{"1 1 0s - - 60s failure"})
	})
}

// Off waits for every connection to the cameras to end, however long.
func TestSwitchOffLate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSwitchTest(t, "cam1")
		s.fr.obeys("cam1")
		s.start()
		defer s.stop()
		s.request(true)
		s.wait(5 * time.Second)
		s.fr.mu.Lock()
		s.fr.streams = []string{"cam1"} // a live view that stays open
		s.fr.mu.Unlock()
		s.request(false)
		s.wait(60 * time.Second)
		s.checkState("turning_off: Something is still connected to Room cam1.")
		if err := s.request(true); err == nil || !strings.Contains(err.Error(), "still turning off") {
			t.Errorf("on while turning off: %v", err)
		}
		s.fr.mu.Lock()
		s.fr.streams = nil
		s.fr.mu.Unlock()
		s.wait(time.Second)
		s.checkState("off")
		s.check("notices", s.notices(), []string{
			"3s Monitoring is on. Alice turned it on.",
			"65s Alice turned monitoring off, but it isn't off yet. Something is still connected to Room cam1. The hub keeps trying.",
			"66s Monitoring is off now.",
		})
		s.check("sessions", s.sessions(), []string{"1 1 0s 3s 5s 66s user"})
	})
}

// A camera Frigate still tries to reach isn't off, whatever the profile.
func TestSwitchOffWaitsForEveryCamera(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSwitchTest(t, "cam1", "cam2")
		s.fr.set(func(st *ingest.State) { running(st, "off", "offline", "cam2") })
		s.start()
		defer s.stop()
		s.checkState("turning_off: Room cam2 didn't turn off.")
		s.fr.set(func(st *ingest.State) { running(st, "off", "disabled", "cam2") })
		s.wait(time.Second)
		s.checkState("off")
		s.check("commands", s.fr.commands(), nil)
	})
}

// Turning off while turning on stops the switch; the engine never ran.
func TestSwitchCancelled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSwitchTest(t, "cam1")
		s.fr.obeys("cam1")
		s.start()
		defer s.stop()
		s.request(true)
		s.wait(time.Second)
		s.request(false)
		s.wait(5 * time.Second)
		s.checkState("off")
		s.check("engine", s.eng.log(), nil)
		s.check("sessions", s.sessions(), []string{"1 1 0s - 1s 2s user"})
		s.check("notices", s.notices(), []string{"2s Monitoring is off. Alice turned it off."})
	})
}

func TestSwitchRefusals(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSwitchTest(t, "cam1", "cam2")
		s.start()
		defer s.stop()
		on := false
		s.fr.cfg.Cameras["cam2"] = frigate.CameraConfig{}
		for _, c := range []struct {
			change func(*ingest.State)
			want   string
		}{
			{func(st *ingest.State) {}, `Monitoring can't turn on. Frigate's "off" profile doesn't turn off Room cam2.`},
			{func(st *ingest.State) { st.Frigate = "offline" }, "Monitoring can't turn on. The hub can't reach Frigate."},
			{func(st *ingest.State) { st.Frigate = "stopped" }, "Monitoring can't turn on. Frigate isn't running."},
			{func(st *ingest.State) { st.Broker = false }, "Monitoring can't turn on. The hub can't reach the message broker."},
		} {
			s.fr.set(c.change)
			if err := s.request(true); err == nil || err.Error() != c.want {
				t.Errorf("refused with %v, want %q", err, c.want)
			}
		}
		// Frigate going down doesn't turn any camera on.
		if err := s.request(on); err == nil || err.Error() != "Monitoring is already off." {
			t.Errorf("off while Frigate is down: %v", err)
		}
		s.fr.set(func(st *ingest.State) { st.Broker, st.Frigate = true, "online" })
		s.wait(time.Second)
		if err := s.request(on); err == nil || err.Error() != "Monitoring is already off." {
			t.Errorf("off twice: %v", err)
		}
		delete(s.fr.cfg.Cameras, "cam2")
		if err := s.request(true); err == nil || err.Error() != "Monitoring can't turn on. Frigate has no camera for Room cam2." {
			t.Errorf("a camera Frigate lacks: %v", err)
		}
		s.fr.cfg = nil
		if err := s.request(true); err == nil || err.Error() != "Monitoring can't turn on: Frigate's config couldn't be read." {
			t.Errorf("no config: %v", err)
		}
		s.check("sessions", s.sessions(), nil)
		s.check("commands", s.fr.commands(), nil)

		none := newSwitchTest(t)
		none.start()
		defer none.stop()
		if err := none.request(true); err == nil || err.Error() != "Monitoring can't turn on: no camera is active." {
			t.Errorf("no camera: %v", err)
		}
	})
}

// A hub restart in each state: the new hub carries on with what was asked
// last, and tells the phones only what changed or went wrong.
func TestSwitchResumes(t *testing.T) {
	ctx := context.Background()
	at := func(s float64) time.Time { return bubbleStart.Add(time.Duration(s * float64(time.Second))) }

	t.Run("off", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := newSwitchTest(t, "cam1")
			s.start()
			defer s.stop()
			s.checkState("off")
			s.check("commands", s.fr.commands(), nil)
			s.check("notices", s.notices(), nil)
		})
	})

	t.Run("on, stopped", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := newSwitchTest(t, "cam1")
			s.fr.obeys("cam1")
			s.start()
			s.request(true)
			s.wait(5 * time.Second)
			s.stop()
			s.check("sessions after the stop", s.sessions(), []string{"1 1 0s 3s - 5s restart"})
			s.wait(10 * time.Second)
			s.start()
			defer s.stop()
			s.checkState("on")
			s.check("sessions", s.sessions(), []string{"1 1 0s 3s - 5s restart", "2 hub 15s 15s - - -"})
			s.check("engine", s.eng.log(), []string{"begin 3s session 1 [cam1] down []", "begin 15s session 2 [cam1] down []"})
			s.check("notices", s.notices(), []string{"3s Monitoring is on. Alice turned it on."})
			s.check("commands", s.fr.commands(), []string{"0s none"})
		})
	})

	t.Run("on, crashed", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := newSwitchTest(t, "cam1")
			id, _ := s.st.RequestMonitoring(ctx, at(0), s.alice, []int64{1})
			s.st.ConfirmMonitoring(ctx, id, at(3), []int64{1})
			s.st.AddHealthSamples(ctx, []store.HealthSample{{At: at(60)}})
			s.fr.set(func(st *ingest.State) { running(st, "none", "online", "cam1") })
			s.wait(100 * time.Second)
			s.start()
			defer s.stop()
			s.checkState("on")
			s.check("sessions", s.sessions(), []string{"1 1 0s 3s - 60s hub_down", "2 hub 100s 100s - - -"})
			s.check("notices", s.notices(), nil)
		})
	})

	t.Run("turning on", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := newSwitchTest(t, "cam1")
			s.st.RequestMonitoring(ctx, at(0), s.alice, []int64{1})
			s.fr.obeys("cam1")
			s.wait(10 * time.Second)
			s.start()
			defer s.stop()
			s.wait(3 * time.Second)
			s.checkState("on")
			s.check("sessions", s.sessions(), []string{"1 1 0s 13s - - -"})
			s.check("notices", s.notices(), []string{"13s Monitoring is on. Alice turned it on."})
		})
	})

	// A person's turn-on that the hub carries on doesn't give up either.
	t.Run("turning on, late", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := newSwitchTest(t, "cam1")
			s.st.RequestMonitoring(ctx, at(0), s.alice, []int64{1})
			s.wait(10 * time.Second)
			s.start()
			defer s.stop()
			s.wait(10 * time.Minute)
			s.checkState("turning_on: Waiting for Frigate to switch the cameras on.")
			s.fr.set(func(st *ingest.State) { running(st, "none", "online", "cam1") })
			s.wait(time.Second)
			s.checkState("on")
			s.check("sessions", s.sessions(), []string{"1 1 0s 611s - - -"})
			s.check("notices", s.notices(), []string{
				"310s Monitoring isn't back on yet. Waiting for Frigate to switch the cameras on. The hub keeps trying.",
				"611s Monitoring is on. Alice turned it on."})
		})
	})

	// When the hub can't read how monitoring was, it turns it off and says so.
	t.Run("records unreadable", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := newSwitchTest(t, "cam1")
			s.fr.set(func(st *ingest.State) { running(st, "none", "online", "cam1") })
			s.fr.obeys("cam1")
			s.st.Close()
			s.start()
			defer s.stop()
			s.wait(5 * time.Second)
			s.checkState("off")
			s.check("commands", s.fr.commands(), []string{"0s off"})
			s.check("notices", s.notices(), []string{
				"0s Monitoring couldn't be restored after the hub restarted, so it is off. Turn it on again if it should be on."})
		})
	})

	t.Run("turning off", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := newSwitchTest(t, "cam1")
			id, _ := s.st.RequestMonitoring(ctx, at(0), s.alice, []int64{1})
			s.st.ConfirmMonitoring(ctx, id, at(3), []int64{1})
			s.st.RequestMonitoringEnd(ctx, id, at(5), s.alice)
			s.fr.set(func(st *ingest.State) { running(st, "none", "online", "cam1") })
			s.fr.obeys("cam1")
			s.wait(10 * time.Second)
			s.start()
			defer s.stop()
			s.wait(3 * time.Second)
			s.checkState("off")
			s.check("commands", s.fr.commands(), []string{"10s off"})
			s.check("sessions", s.sessions(), []string{"1 1 0s 3s 5s 13s user"})
			s.check("notices", s.notices(), []string{"13s Monitoring is off. Alice turned it off."})
			s.check("engine", s.eng.log(), nil)
		})
	})

	t.Run("on, Frigate down", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := newSwitchTest(t, "cam1")
			id, _ := s.st.RequestMonitoring(ctx, at(0), s.alice, []int64{1})
			s.st.ConfirmMonitoring(ctx, id, at(3), []int64{1})
			s.st.EndMonitoring(ctx, id, at(5), "restart")
			s.fr.set(func(st *ingest.State) { st.Frigate = "stopped" })
			s.start()
			defer s.stop()
			s.wait(10 * time.Minute)
			s.checkState("turning_on: Frigate isn't running.")
			s.fr.set(func(st *ingest.State) { st.Frigate = "online"; running(st, "none", "online", "cam1") })
			s.wait(time.Second)
			s.checkState("on")
			s.check("notices", s.notices(), []string{
				"300s Monitoring isn't back on yet. Frigate isn't running. The hub keeps trying.",
				"601s Monitoring is back on.",
			})
		})
	})

	t.Run("off, Frigate stopped", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := newSwitchTest(t, "cam1")
			s.fr.set(func(st *ingest.State) { st.Frigate = "stopped" })
			s.start()
			defer s.stop()
			s.wait(10 * time.Minute)
			s.checkState("turning_off: Frigate isn't running.")
			s.fr.set(func(st *ingest.State) { st.Frigate = "online" })
			s.wait(time.Second)
			s.checkState("off")
			s.check("notices", s.notices(), nil)
		})
	})

	// When the broker has lost Frigate, its cameras may still run.
	t.Run("off, Frigate unreachable", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := newSwitchTest(t, "cam1")
			s.fr.set(func(st *ingest.State) { st.Frigate = "offline" })
			s.start()
			defer s.stop()
			s.wait(5 * time.Minute)
			s.checkState("turning_off: The hub can't reach Frigate.")
			s.check("notices", s.notices(), []string{
				"300s Monitoring is off, but a camera may be on. The hub can't reach Frigate. The hub keeps trying."})
		})
	})

	// Without the broker, the hub can't tell whether a camera is on.
	t.Run("off, broker down", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := newSwitchTest(t, "cam1")
			s.fr.set(func(st *ingest.State) { st.Broker = false })
			s.start()
			defer s.stop()
			s.wait(5 * time.Minute)
			s.checkState("turning_off: The hub can't reach the message broker.")
			s.check("notices", s.notices(), []string{
				"300s Monitoring is off, but a camera may be on. The hub can't reach the message broker. The hub keeps trying."})
		})
	})

	// After the hub or Frigate connects, a camera that runs reports within
	// 10 seconds; its silence until then isn't off.
	t.Run("off, statuses not heard yet", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := newSwitchTest(t, "cam1", "cam2")
			s.fr.set(func(st *ingest.State) { st.BrokerSince, st.FrigateSince = time.Now(), time.Now() })
			s.start()
			defer s.stop()
			s.checkState("turning_off: Waiting to hear from every camera.")
			s.wait(8 * time.Second)
			s.fr.set(func(st *ingest.State) { running(st, "off", "online", "cam2") })
			s.wait(10 * time.Second)
			s.checkState("turning_off: Room cam2 didn't turn off.")
			s.fr.set(func(st *ingest.State) { running(st, "off", "disabled", "cam2") })
			s.wait(time.Second)
			s.checkState("off")
			s.check("notices", s.notices(), nil)
		})
	})

	// Something reads a camera's stream while monitoring is off.
	t.Run("off, a stream connects", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := newSwitchTest(t, "cam1")
			s.start()
			defer s.stop()
			s.wait(5 * time.Second)
			s.fr.connect("cam1")
			s.wait(10 * time.Second)
			s.checkState("turning_off: Something is still connected to Room cam1.")
			s.wait(time.Minute)
			s.fr.connect()
			s.wait(time.Second)
			s.checkState("off")
			s.check("notices", s.notices(), []string{
				"71s Monitoring is off, but a camera may be on. Something is still connected to Room cam1. The hub keeps trying.",
				"76s Monitoring is off now."})
			s.check("events", queryDir(t, s.dir, "SELECT detail FROM system_event WHERE kind = 'monitoring_drift'"),
				[]string{"1 streams connected"})
			s.check("commands", s.fr.commands(), nil)
		})
	})

	// Frigate starts without its saved profile while monitoring is off.
	t.Run("off, cameras turned on", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := newSwitchTest(t, "cam1")
			s.fr.obeys("cam1")
			s.start()
			defer s.stop()
			s.wait(10 * time.Second)
			s.fr.set(func(st *ingest.State) { running(st, "none", "online", "cam1") })
			s.wait(time.Second)
			s.checkState("turning_off: Waiting for Frigate to switch the cameras off.")
			s.wait(3 * time.Second)
			s.checkState("off")
			s.check("commands", s.fr.commands(), []string{"11s off"})
			s.check("notices", s.notices(), nil)
			s.check("events", queryDir(t, s.dir, "SELECT detail FROM system_event WHERE kind = 'monitoring_drift'"),
				[]string{`profile "none", 1 cameras running`})
		})
	})
}

// Frigate 0.18.3 announces no profile as it starts, before it applies its
// saved one: off goes out again at once, recorded as a plain event, not as
// drift. A camera that reports anything but disabled is drift.
func TestDriftOnlyWhenACameraRuns(t *testing.T) {
	t.Run("a start that announces no profile", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := newSwitchTest(t, "cam1")
			s.fr.obeys("cam1")
			s.start()
			defer s.stop()
			s.wait(20 * time.Second)
			s.fr.set(func(st *ingest.State) { running(st, "none", "disabled", "cam1") })
			s.wait(time.Second)
			s.wait(20 * time.Second)
			s.checkState("off")
			s.check("commands", s.fr.commands(), []string{"21s off"})
			s.check("drift", queryDir(t, s.dir, "SELECT detail FROM system_event WHERE kind = 'monitoring_drift'"), nil)
			s.check("events", queryDir(t, s.dir, "SELECT detail FROM system_event WHERE kind = 'profile_reapplied'"),
				[]string{`Frigate announced profile "none" with every camera off`})
			s.check("notices", s.notices(), nil)
		})
	})
	t.Run("a camera hears", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := newSwitchTest(t, "cam1")
			s.fr.obeys("cam1")
			s.start()
			defer s.stop()
			s.wait(20 * time.Second)
			s.fr.set(func(st *ingest.State) {
				running(st, "none", "disabled", "cam1")
				st.Cameras["cam1"]["audio"] = "online"
			})
			s.wait(time.Second)
			s.check("drift", queryDir(t, s.dir, "SELECT detail FROM system_event WHERE kind = 'monitoring_drift'"),
				[]string{`profile "none", 1 cameras running`})
			s.check("events", queryDir(t, s.dir, "SELECT detail FROM system_event WHERE kind = 'profile_reapplied'"), nil)
		})
	})
}

// A camera with an audio input whose audio detection hasn't started 15 s
// after monitoring came on is told, once; one that hears isn't.
func TestTurnOnChecksHearing(t *testing.T) {
	listening := func(s *switchTest, cams ...string) {
		for _, c := range cams {
			cc := s.fr.cfg.Cameras[c]
			cc.Audio.Enabled = true
			cc.FFmpeg.Inputs = []frigate.Input{{Roles: []string{"detect", "record", "audio"}}}
			s.fr.cfg.Cameras[c] = cc
		}
	}
	synctest.Test(t, func(t *testing.T) {
		s := newSwitchTest(t, "cam1", "cam2", "cam3")
		listening(s, "cam1", "cam2")
		s.fr.obeys("cam1", "cam2", "cam3")
		s.start()
		defer s.stop()
		if err := s.request(true); err != nil {
			t.Fatal(err)
		}
		s.wait(5 * time.Second)
		s.fr.set(func(st *ingest.State) { st.Cameras["cam2"]["audio"] = "online" })
		s.wait(30 * time.Second)
		want := []string{"3s Monitoring is on. Alice turned it on.",
			"18s Monitoring is on, but the hub can't hear Room cam1: Frigate hasn't started listening there."}
		s.check("notices", s.notices(), want)
		s.check("events", queryDir(t, s.dir, "SELECT format('%s %s', "+secCol("at")+", detail) FROM system_event WHERE kind = 'audio_missing'"), want[1:2])
		s.fr.set(func(st *ingest.State) { st.Cameras["cam1"]["audio"] = "online" })
		s.wait(time.Minute)
		s.check("notices once", s.notices(), want)
	})
}

// open asks for a live stream as the Live screen does, for session 1.
func (s *switchTest) open(camera int64) error {
	ls, err := s.views.Open(context.Background(), s.alice, 1, camera)
	if err == nil {
		s.t.Cleanup(ls.Close)
	}
	return err
}

// Live video plays only while monitoring is on, for the session's cameras,
// and asking for off closes it at once, even while the switch is busy.
func TestSwitchClosesLiveVideo(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSwitchTest(t, "cam1", "cam2")
		src := &fakeSource{}
		s.views = newViewers(src)
		s.fr.obeys("cam1", "cam2")
		s.start()
		defer s.stop()
		refusedWith(t, "while off", s.open(1), http.StatusConflict)

		if err := s.request(true); err != nil {
			t.Fatal(err)
		}
		refusedWith(t, "while turning on", s.open(1), http.StatusConflict)
		s.wait(3 * time.Second)
		s.checkState("on")
		if got := s.feed.Live().Cameras; !slices.Equal(got, []web.LiveCamera{{ID: 1, Name: "cam1"}, {ID: 2, Name: "cam2"}}) {
			t.Errorf("cameras on the Live screen: %v", got)
		}
		if err := s.open(1); err != nil {
			t.Fatal(err)
		}

		// The switch is stuck reading Frigate's state when off is asked for.
		hold := make(chan struct{})
		s.fr.mu.Lock()
		s.fr.hold = hold
		s.fr.mu.Unlock()
		s.wait(time.Second)
		done := make(chan error, 1)
		go func() { done <- s.m.Request(context.Background(), s.alice, false) }()
		synctest.Wait()
		if got := src.playing(); len(got) != 0 {
			t.Errorf("still playing while the switch is busy: %v", got)
		}
		refusedWith(t, "while off waits for the switch", s.open(1), http.StatusConflict)

		s.fr.mu.Lock()
		s.fr.hold = nil
		s.fr.mu.Unlock()
		close(hold)
		synctest.Wait()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		refusedWith(t, "while turning off", s.open(1), http.StatusConflict)
		s.wait(3 * time.Second)
		s.checkState("off")
		if got := s.feed.Live().Cameras; got != nil {
			t.Errorf("cameras on the Live screen while off: %v", got)
		}
		refusedWith(t, "while off again", s.open(1), http.StatusConflict)

		if err := s.request(true); err != nil {
			t.Fatal(err)
		}
		s.wait(3 * time.Second)
		if err := s.open(2); err != nil {
			t.Errorf("on again: %v", err)
		}
	})
}

// A request for off that never reaches the switch closes the streams but
// leaves monitoring, and watching, on.
func TestSwitchOffGivenUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSwitchTest(t, "cam1")
		src := &fakeSource{}
		s.views = newViewers(src)
		s.fr.obeys("cam1")
		s.start()
		defer s.stop()
		if err := s.request(true); err != nil {
			t.Fatal(err)
		}
		s.wait(3 * time.Second)
		if err := s.open(1); err != nil {
			t.Fatal(err)
		}
		hold := make(chan struct{})
		s.fr.mu.Lock()
		s.fr.hold = hold
		s.fr.mu.Unlock()
		s.wait(time.Second)
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := s.m.Request(ctx, s.alice, false); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("request: %v", err)
		}
		if got := src.playing(); len(got) != 0 {
			t.Errorf("still playing: %v", got)
		}
		s.fr.mu.Lock()
		s.fr.hold = nil
		s.fr.mu.Unlock()
		close(hold)
		s.wait(time.Second)
		s.checkState("on")
		if err := s.open(1); err != nil {
			t.Errorf("watching after the request was given up: %v", err)
		}
	})
}
