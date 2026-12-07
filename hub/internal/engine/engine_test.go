package engine

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// t0 is the fixed fake date test data uses.
var t0 = time.Date(2000, 1, 3, 12, 0, 0, 0, time.UTC)

func at(s float64) time.Time { return t0.Add(time.Duration(s * float64(time.Second))) }

var testSettings = Settings{RestAfter: 180 * time.Second, WakeAfter: 30 * time.Second,
	HiddenAfter: 30 * time.Second, SoundGap: 10 * time.Second}

// run drives an engine the way the hub does: inputs are added as they
// arrive, and Advance runs every second.
type run struct {
	t     *testing.T
	e     *Engine
	clock float64
	out   []Change
}

func start(t *testing.T, cameras ...string) *run {
	r := &run{t: t, e: New()}
	r.e.Start(t0, testSettings, cameras)
	return r
}

// until advances the clock to s, a second at a time.
func (r *run) until(s float64) {
	for r.clock < s {
		r.clock = min(r.clock+1, s)
		r.out = append(r.out, r.e.Advance(at(r.clock))...)
	}
}

// add queues inputs, as if they arrived now.
func (r *run) add(ins ...Input) {
	for _, in := range ins {
		r.e.Add(in)
	}
}

// stop ends the session at s and returns every change as a line.
func (r *run) stop(s float64) []string {
	r.until(s)
	r.out = append(r.out, r.e.Stop(at(s))...)
	return lines(r.out)
}

func lines(cs []Change) []string {
	var out []string
	for _, c := range cs {
		s := fmt.Sprintf("%.1f ", c.At.Sub(t0).Seconds())
		switch c.Kind {
		case PeriodStarted:
			s += fmt.Sprintf("start %d %s %s", c.Ref, c.State, c.Camera)
		case PeriodEnded:
			s += fmt.Sprintf("end %d", c.Ref)
		case EpisodeStarted:
			s += fmt.Sprintf("heard %d %s %s n=%d%s", c.Ref, c.Sound, c.Camera, c.Detections, dbfs(c))
		case EpisodeEnded:
			s += fmt.Sprintf("quiet %d n=%d%s", c.Ref, c.Detections, dbfs(c))
		case OutageStarted:
			s += fmt.Sprintf("down %d %s %s", c.Ref, c.Camera, c.Cause)
		case OutageEnded:
			s += fmt.Sprintf("up %d", c.Ref)
		}
		out = append(out, strings.TrimSpace(s))
	}
	return out
}

func dbfs(c Change) string {
	if c.PeakDBFS == nil {
		return ""
	}
	return fmt.Sprintf(" peak=%.1f mean=%.1f", *c.PeakDBFS, *c.MeanDBFS)
}

func sight(s float64, cam, obj string, moving bool) Input {
	return Input{Kind: Sighting, At: at(s), Camera: cam, Object: obj, Moving: moving}
}

func gone(s float64, cam, obj string, moving bool) Input {
	return Input{Kind: Gone, At: at(s), Camera: cam, Object: obj, Moving: moving}
}

func down(s float64, cam string, cause Cause) Input {
	return Input{Kind: Coverage, At: at(s), Camera: cam, Cause: cause}
}

func up(s float64, cam string) Input { return Input{Kind: Coverage, At: at(s), Camera: cam} }

func motion(s float64, cam string) Input { return Input{Kind: Motion, At: at(s), Camera: cam} }

func heard(s float64, cam string, sound Sound) Input {
	return Input{Kind: SoundHeard, At: at(s), Camera: cam, Sound: sound}
}

func level(s float64, cam string, db float64) Input {
	return Input{Kind: Level, At: at(s), Camera: cam, DBFS: db}
}

// updates are a tracked object's messages every few seconds from one time
// up to, but not including, another.
func updates(cam, obj string, from, to, every float64, moving bool) []Input {
	var ins []Input
	for s := from; s < to; s += every {
		ins = append(ins, sight(s, cam, obj, moving))
	}
	return ins
}

func check(t *testing.T, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("got:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
}

func TestRestAndWake(t *testing.T) {
	r := start(t, "cam1")
	r.add(updates("cam1", "a", 5, 60, 5, true)...)
	// Still from 60. A 12 s roll at 400 doesn't wake him; walking from 600 does.
	r.add(updates("cam1", "a", 60, 400, 60, false)...)
	r.add(sight(400, "cam1", "a", true), sight(412, "cam1", "a", false))
	r.add(updates("cam1", "a", 470, 600, 60, false)...)
	r.add(updates("cam1", "a", 600, 700, 5, true)...)
	check(t, r.stop(700),
		"0.0 start 1 active cam1",
		"60.0 end 1",
		"60.0 start 2 resting cam1",
		"600.0 end 2",
		"600.0 start 3 active cam1",
		"700.0 end 3")
}

func TestNotVisibleWaits(t *testing.T) {
	r := start(t, "cam1")
	r.add(updates("cam1", "a", 2, 100, 5, true)...)
	r.add(gone(100, "cam1", "a", true))
	// Lost for 10 s, then tracked again as a new object: no change.
	r.add(updates("cam1", "b", 110, 200, 5, true)...)
	r.add(gone(200, "cam1", "b", true))
	check(t, r.stop(300),
		"0.0 start 1 active cam1",
		"200.0 end 1",
		"200.0 start 2 not_visible",
		"300.0 end 2")
}

func TestStartUnseen(t *testing.T) {
	r := start(t, "cam1")
	r.add(updates("cam1", "a", 90, 120, 5, true)...)
	check(t, r.stop(120),
		"0.0 start 1 not_visible",
		"90.0 end 1",
		"90.0 start 2 active cam1",
		"120.0 end 2")
}

func TestLostStillStaysResting(t *testing.T) {
	r := start(t, "cam1")
	r.add(updates("cam1", "a", 1, 300, 60, false)...)
	r.add(gone(300, "cam1", "a", false))
	// Nothing moves for 20 minutes: still resting. Tracked again, still: the
	// same rest. Lost again, then motion: not visible from the motion.
	r.add(updates("cam1", "b", 1500, 1600, 60, false)...)
	r.add(gone(1600, "cam1", "b", false))
	r.add(motion(2500, "cam1"), motion(2520, "cam1"))
	check(t, r.stop(2600),
		"0.0 start 1 active cam1",
		"1.0 end 1",
		"1.0 start 2 resting cam1",
		"2500.0 end 2",
		"2500.0 start 3 not_visible",
		"2600.0 end 3")
}

func TestLostMovingIsNotHeld(t *testing.T) {
	r := start(t, "cam1")
	r.add(updates("cam1", "a", 1, 300, 60, false)...)
	// He gets up and is lost 10 s later: too short to count as active, but
	// he wasn't last seen still, so he isn't held as resting.
	r.add(sight(300, "cam1", "a", true), gone(310, "cam1", "a", true))
	check(t, r.stop(400),
		"0.0 start 1 active cam1",
		"1.0 end 1",
		"1.0 start 2 resting cam1",
		"310.0 end 2",
		"310.0 start 3 not_visible",
		"400.0 end 3")
}

func TestMotionBeforeLossDoesNotEndRest(t *testing.T) {
	r := start(t, "cam1")
	r.add(motion(200, "cam1"))
	r.add(updates("cam1", "a", 1, 300, 60, false)...)
	r.add(gone(300, "cam1", "a", false))
	check(t, r.stop(1000),
		"0.0 start 1 active cam1",
		"1.0 end 1",
		"1.0 start 2 resting cam1",
		"1000.0 end 2")
}

func TestSilentObjectGoesStale(t *testing.T) {
	r := start(t, "cam1")
	// Updates stop at 100 without an end, as when Frigate stops.
	r.add(updates("cam1", "a", 1, 101, 5, true)...)
	check(t, r.stop(300),
		"0.0 start 1 active cam1",
		"96.0 end 1",
		"96.0 start 2 not_visible",
		"300.0 end 2")
}

func TestHandover(t *testing.T) {
	r := start(t, "cam1", "cam2", "cam3")
	r.add(updates("cam1", "a", 1, 110, 5, true)...)
	// Both see him at the doorway from 100; cam1 keeps him until it loses
	// him. Then from cam2 to cam3 with 8 s unseen between them.
	r.add(updates("cam2", "b", 100, 200, 5, true)...)
	r.add(gone(110, "cam1", "a", true), gone(200, "cam2", "b", true))
	r.add(updates("cam3", "c", 208, 260, 5, true)...)
	check(t, r.stop(260),
		"0.0 start 1 active cam1",
		"110.0 end 1",
		"110.0 start 2 active cam2",
		"208.0 end 2",
		"208.0 start 3 active cam3",
		"260.0 end 3")
}

func TestHandoverWhileStill(t *testing.T) {
	r := start(t, "cam1", "cam2")
	// Lying where both cameras see him; cam1 loses him, cam2 doesn't.
	r.add(updates("cam1", "a", 1, 400, 60, false)...)
	r.add(updates("cam2", "b", 1, 600, 60, false)...)
	r.add(gone(400, "cam1", "a", false))
	check(t, r.stop(600),
		"0.0 start 1 active cam1",
		"1.0 end 1",
		"1.0 start 2 resting cam1",
		"400.0 end 2",
		"400.0 start 3 resting cam2",
		"600.0 end 3")
}

func TestHandoverFromRest(t *testing.T) {
	r := start(t, "cam1", "cam2")
	// Resting, then lost still on cam1; seen walking on cam2: active there.
	// Lying down on cam2 and lost there, then seen still on cam1 again (as
	// where cameras overlap): still resting, now on cam1.
	r.add(updates("cam1", "a", 1, 300, 60, false)...)
	r.add(gone(300, "cam1", "a", false))
	r.add(updates("cam2", "b", 320, 330, 5, true)...)
	r.add(updates("cam2", "b", 330, 600, 60, false)...)
	r.add(gone(600, "cam2", "b", false))
	r.add(updates("cam1", "c", 700, 800, 60, false)...)
	check(t, r.stop(800),
		"0.0 start 1 active cam1",
		"1.0 end 1",
		"1.0 start 2 resting cam1",
		"320.0 end 2",
		"320.0 start 3 active cam2",
		"330.0 end 3",
		"330.0 start 4 resting cam2",
		"700.0 end 4",
		"700.0 start 5 resting cam1",
		"800.0 end 5")
}

func TestLateInputsAreReordered(t *testing.T) {
	// Still from 60, so resting is due at 240, but a moving update stamped
	// 239.5 arrives at 242.2, after messages stamped later: within Lateness,
	// it still counts, so he never rests.
	r := start(t, "cam1")
	r.add(sight(1, "cam1", "a", true), sight(60, "cam1", "a", false), sight(120, "cam1", "a", false), sight(180, "cam1", "a", false))
	r.until(242.2)
	r.add(sight(239.5, "cam1", "a", true))
	r.add(updates("cam1", "a", 245, 300, 5, true)...)
	check(t, r.stop(300),
		"0.0 start 1 active cam1",
		"300.0 end 1")

	// The same update arriving later than that is applied when it arrives.
	r = start(t, "cam1")
	r.add(sight(1, "cam1", "a", true), sight(60, "cam1", "a", false), sight(120, "cam1", "a", false), sight(180, "cam1", "a", false))
	r.until(243.5)
	r.add(sight(239.5, "cam1", "a", true))
	check(t, r.stop(250),
		"0.0 start 1 active cam1",
		"60.0 end 1",
		"60.0 start 2 resting cam1",
		"250.0 end 2")
}

func TestSoundEpisodes(t *testing.T) {
	r := start(t, "cam1", "cam2")
	// Barking for 10 s, a 5 s pause, 5 s more: one episode of 15. Loudness
	// from the second before the first detection to the last one counts;
	// after the last, it doesn't.
	r.add(level(9.5, "cam1", -40), level(8, "cam1", -70))
	for s := 10.0; s < 20; s++ {
		r.add(heard(s, "cam1", Bark), level(s+0.5, "cam1", -20-s))
	}
	for s := 25.0; s < 30; s++ {
		r.add(heard(s, "cam1", Bark))
	}
	r.add(level(29.5, "cam1", -10))
	// Whining at the same time is its own episode, and so is barking on cam2.
	r.add(heard(12, "cam1", Whine), heard(14, "cam2", Bark))
	// A bark 10.5 s after the last one starts a new episode, with no loudness.
	r.add(heard(39.5, "cam1", Bark))
	check(t, r.stop(60),
		"10.0 heard 1 bark cam1 n=1 peak=-40.0 mean=-40.0",
		"12.0 heard 2 whine cam1 n=1 peak=-31.0 mean=-31.0",
		"14.0 heard 3 bark cam2 n=1",
		"12.0 quiet 2 n=1 peak=-31.0 mean=-31.0",
		"14.0 quiet 3 n=1",
		"0.0 start 4 not_visible",
		"29.0 quiet 1 n=15 peak=-30.0 mean=-35.0",
		"39.5 heard 5 bark cam1 n=1",
		"39.5 quiet 5 n=1",
		"60.0 end 4")
}

func TestIgnored(t *testing.T) {
	e := New()
	e.Add(sight(1, "cam1", "a", true))
	if out := e.Advance(at(10)); out != nil || e.On() || e.Live().On {
		t.Errorf("an idle engine did something: %v", out)
	}
	r := start(t, "cam1")
	r.add(sight(-1, "cam1", "a", true), sight(5, "cam9", "z", true), heard(6, "cam9", Bark))
	check(t, r.stop(60),
		"0.0 start 1 not_visible",
		"60.0 end 1")
}

func TestLiveAndStop(t *testing.T) {
	r := start(t, "cam1", "cam2")
	r.add(updates("cam2", "a", 3, 300, 60, false)...)
	r.add(heard(290, "cam1", Howl), heard(291, "cam2", Bark))
	r.until(295)
	want := Live{On: true, State: Resting, Camera: "cam2", Since: at(3), Sounds: []LiveSound{
		{Camera: "cam1", Sound: Howl, Since: at(290)}, {Camera: "cam2", Sound: Bark, Since: at(291)}}}
	if got := r.e.Live(); !equalLive(got, want) {
		t.Errorf("live %+v, want %+v", got, want)
	}
	check(t, r.stop(295),
		"0.0 start 1 active cam2",
		"3.0 end 1",
		"3.0 start 2 resting cam2",
		"290.0 heard 3 howl cam1 n=1",
		"291.0 heard 4 bark cam2 n=1",
		"295.0 end 2",
		"290.0 quiet 3 n=1",
		"291.0 quiet 4 n=1")
	if r.e.On() || r.e.Live().On {
		t.Error("still on after Stop")
	}
	// Refs keep counting in the next session, so no two outputs share one.
	r.e.Start(at(400), testSettings, []string{"cam1"})
	if out := r.e.Stop(at(500)); len(out) != 2 || out[0].Ref != 5 {
		t.Errorf("next session: %v", lines(out))
	}
}

func equalLive(a, b Live) bool {
	return a.On == b.On && a.State == b.State && a.Camera == b.Camera && a.Since.Equal(b.Since) &&
		slices.EqualFunc(a.Sounds, b.Sounds, func(x, y LiveSound) bool {
			return x.Camera == y.Camera && x.Sound == y.Sound && x.Since.Equal(y.Since)
		})
}

// While the camera that has him is down, no camera can say where he is.
func TestCameraDownWithHim(t *testing.T) {
	r := start(t, "cam1", "cam2")
	r.add(updates("cam1", "a", 1, 100, 5, true)...)
	// A late update from before the outage still counts; one after it doesn't.
	r.add(down(100, "cam1", CameraOffline), sight(98, "cam1", "a", true), sight(105, "cam1", "a", true))
	r.add(up(200, "cam1"))
	r.add(updates("cam1", "b", 250, 300, 5, true)...)
	check(t, r.stop(300),
		"0.0 start 1 active cam1",
		"100.0 down 2 cam1 offline",
		"100.0 end 1",
		"100.0 start 3 no_data",
		"200.0 up 2",
		"200.0 end 3",
		"200.0 start 4 not_visible",
		"250.0 end 4",
		"250.0 start 5 active cam1",
		"300.0 end 5")
}

// While another camera is down, a working camera that has him keeps his
// state. Once none has him, it's no data, also when he was last seen still.
func TestCameraDownElsewhere(t *testing.T) {
	r := start(t, "cam1", "cam2")
	r.add(updates("cam1", "a", 1, 400, 60, false)...)
	r.add(down(300, "cam2", CameraOffline))
	r.add(gone(400, "cam1", "a", false))
	r.add(up(600, "cam2"))
	check(t, r.stop(700),
		"0.0 start 1 active cam1",
		"1.0 end 1",
		"1.0 start 2 resting cam1",
		"300.0 down 3 cam2 offline",
		"400.0 end 2",
		"400.0 start 4 no_data",
		"600.0 up 3",
		"600.0 end 4",
		"600.0 start 5 not_visible",
		"700.0 end 5")
}

// Not visible turns to no data as soon as a camera stops, since he may be
// where it can't see. Frigate stopping stops every camera; each comes back
// when it reports in. A camera that is down when the session starts is an
// outage from the start.
func TestFrigateDown(t *testing.T) {
	r := start(t, "cam1", "cam2", "cam3")
	r.add(down(0, "cam3", CameraOffline))
	r.add(updates("cam1", "a", 10, 50, 5, true)...)
	r.add(gone(50, "cam1", "a", true))
	r.add(down(120, "", FrigateDown))
	r.add(up(200, "cam1"), up(210, "cam2"), up(215, "cam3"))
	r.add(updates("cam2", "b", 230, 260, 5, true)...)
	check(t, r.stop(260),
		"0.0 down 1 cam3 offline",
		"0.0 start 2 no_data",
		"10.0 end 2",
		"10.0 start 3 active cam1",
		"50.0 end 3",
		"50.0 start 4 no_data",
		"120.0 down 5 cam1 frigate_down",
		"120.0 down 6 cam2 frigate_down",
		"200.0 up 5",
		"210.0 up 6",
		"215.0 up 1",
		"230.0 end 4",
		"230.0 start 7 active cam2",
		"260.0 end 7")
}

// Stopping ends open outages; Live lists the cameras down.
func TestStopEndsOutages(t *testing.T) {
	r := start(t, "cam1", "cam2")
	r.add(down(10, "cam2", BrokerDown))
	r.until(20)
	if l := r.e.Live(); l.State != NoData || !slices.Equal(l.Down, []string{"cam2"}) {
		t.Errorf("live: %+v", l)
	}
	check(t, r.stop(50),
		"10.0 down 1 cam2 mqtt_down",
		"10.0 start 2 no_data",
		"50.0 end 2",
		"50.0 up 1")
}
