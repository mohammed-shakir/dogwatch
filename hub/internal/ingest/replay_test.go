package ingest

import (
	"bytes"
	"cmp"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"dogwatch/hub/internal/alert"
	"dogwatch/hub/internal/engine"
	"dogwatch/hub/internal/frigate"
)

var update = flag.Bool("update", false, "rewrite the replay fixtures in testdata from their scenarios")

// replaySettings are the defaults of the engine's settings, and
// alertSettings of the alert rule's.
var (
	replaySettings = engine.Settings{RestAfter: 180 * time.Second, WakeAfter: 30 * time.Second,
		HiddenAfter: 30 * time.Second, SoundGap: 10 * time.Second}
	alertSettings = alert.Settings{After: 3 * time.Second, Cooldown: 300 * time.Second, Gap: 10 * time.Second}
)

// A scenario is a session's worth of Frigate's messages, written out to
// testdata/<name>.jsonl, and the periods and episodes the engine must make of
// them, and the alerts the rule decides. Each change is a line: seconds
// after t0, then what changed. Each alert is a line: Frigate's time of the
// detection that decided it, the camera, the run's first detection, and
// when the hub had it.
type scenario struct {
	name    string
	cameras []string // the session's cameras
	stop    float64  // when the session stops
	build   func() []fixtureMsg
	want    []string
	alerts  []string
}

var scenarios = []scenario{
	{
		// One camera: not visible until he walks in; resting after 3 minutes
		// still, dated from when Frigate marked him stationary; a 25 s stir
		// doesn't wake him; 30 s of moving does, dated from when he started;
		// not visible 30 s after he leaves, dated from when he was last seen;
		// a cat counts as him.
		name: "one_camera_day", cameras: []string{"cam1"}, stop: 1100,
		build: func() []fixtureMsg {
			b := newBuilder([]string{"cam1"})
			b.stats(1100)
			d := b.appear(40, "cam1", "dog").walk(40, 100).still(100, 500)
			d.walk(500, 515).still(515, 700)
			d.walk(700, 800).end(805)
			b.appear(900, "cam1", "cat").walk(900, 960).end(965)
			return b.messages()
		},
		want: []string{
			"0.0 start 1 not_visible",
			"40.0 end 1",
			"40.0 start 2 active cam1",
			"110.0 end 2",
			"110.0 start 3 resting cam1",
			"700.0 end 3",
			"700.0 start 4 active cam1",
			"805.0 end 4",
			"805.0 start 5 not_visible",
			"900.0 end 5",
			"900.0 start 6 active cam1",
			"965.0 end 6",
			"965.0 start 7 not_visible",
			"1100.0 end 7",
		},
	},
	{
		// One camera: he is lying there when the session starts. Lost while
		// lying still, with nothing moving since, he is still resting. A
		// person (not him) walks past just after he is lost, and Frigate
		// finds him again within 30 s as a new object, which starts out
		// moving: for less than the wake time, so no flicker. Motion after
		// he is lost starts the wait for not visible, dated from the motion.
		// An object whose end never arrives goes stale after 2 minutes and
		// ends at its last update.
		name: "one_camera_lost", cameras: []string{"cam1"}, stop: 1000,
		build: func() []fixtureMsg {
			b := newBuilder([]string{"cam1"})
			b.stats(1000)
			b.appear(2, "cam1", "dog").still(2, 300).end(300)
			b.appear(305, "cam1", "person").walk(305, 318).end(320)
			b.appear(325, "cam1", "dog").still(325, 450).end(450)
			b.moved("cam1", 600, 610)
			b.appear(700, "cam1", "dog").walk(700, 760)
			return b.messages()
		},
		want: []string{
			"0.0 start 1 active cam1",
			"12.0 end 1",
			"12.0 start 2 resting cam1",
			"600.0 end 2",
			"600.0 start 3 not_visible",
			"700.0 end 3",
			"700.0 start 4 active cam1",
			"750.0 end 4",
			"750.0 start 5 not_visible",
			"1000.0 end 5",
		},
	},
	{
		// One camera: a movement Frigate reports 2.8 s late, just before he
		// would count as resting, is applied in time order, so he never
		// counts as resting before it.
		name: "one_camera_late", cameras: []string{"cam1"}, stop: 500,
		build: func() []fixtureMsg {
			b := newBuilder([]string{"cam1"})
			b.stats(500)
			d := b.appear(5, "cam1", "dog").walk(5, 20).still(20, 209)
			b.late(2.8)
			d.walk(209, 260).still(260, 480)
			return b.messages()
		},
		want: []string{
			"0.0 start 1 active cam1",
			"270.0 end 1",
			"270.0 start 2 resting cam1",
			"500.0 end 2",
		},
	},
	{
		// One camera's sounds: each sound is its own episode, also when two
		// overlap; detections 10 s apart extend an episode and 11 s apart
		// start a new one; sounds the engine doesn't follow are ignored;
		// Frigate repeating its sounds on reconnect adds no detection; an
		// episode open when the session stops ends at its last detection.
		// Loudness during an episode gives its peak and mean.
		name: "one_camera_sounds", cameras: []string{"cam1"}, stop: 200,
		build: func() []fixtureMsg {
			b := newBuilder([]string{"cam1"}, "cam1")
			b.stats(200)
			b.quiet("cam1", 0, 200)
			b.sound("cam1", "bark", 20, 6, 1, -30)
			b.sound("cam1", "whimper_dog", 22, 3, 2, -45)
			b.sound("cam1", "bark", 60, 2, 10, -32)
			b.sound("cam1", "bark", 81, 1, 1, -32)
			b.sound("cam1", "speech", 100, 3, 1, -40)
			b.sound("cam1", "howl", 120, 5, 2, -25)
			b.sound("cam1", "bark", 195, 2, 1, -35)
			return repeat(b.messages(), "frigate/audio_detections", 125.5)
		},
		want: []string{
			"20.0 heard 1 bark cam1 n=1 peak=-27.5 mean=-27.5",
			"22.0 heard 2 whine cam1 n=1 peak=-27.9 mean=-27.9",
			"0.0 start 3 not_visible",
			"25.0 quiet 1 n=6 peak=-27.1 mean=-28.7",
			"26.0 quiet 2 n=3 peak=-27.1 mean=-32.6",
			"60.0 heard 4 bark cam1 n=1 peak=-29.9 mean=-29.9",
			"70.0 quiet 4 n=2 peak=-29.9 mean=-42.2",
			"81.0 heard 5 bark cam1 n=1 peak=-30.5 mean=-30.5",
			"81.0 quiet 5 n=1 peak=-30.5 mean=-30.5",
			"120.0 heard 6 howl cam1 n=1 peak=-27.4 mean=-27.4",
			"128.0 quiet 6 n=5 peak=-22.4 mean=-25.2",
			"195.0 heard 7 bark cam1 n=1 peak=-36.1 mean=-36.1",
			"200.0 end 3",
			"196.0 quiet 7 n=2 peak=-33.7 mean=-34.9",
		},
		// Six barks alert at the third; two 10 s apart and one after them
		// don't.
		alerts: []string{"22.0 alert cam1 from 20.0, decided 22.06"},
	},
	{
		// Two cameras: while both see him in the doorway, he stays where he
		// was until that camera loses him, then moves on as he was, active.
		// He rests on the second camera. Leaving it, its end arrives after
		// the first camera's new object; both are applied at Frigate's
		// times, so the handover is dated when the first camera saw him.
		// Lost lying still, he is still resting, until he is seen moving on
		// the other camera.
		name: "two_cameras", cameras: []string{"cam1", "cam2"}, stop: 800,
		build: func() []fixtureMsg {
			b := newBuilder([]string{"cam1", "cam2"})
			b.stats(800)
			b.appear(10, "cam1", "dog").walk(10, 62).end(62)
			d := b.appear(55, "cam2", "dog").walk(55, 120).still(120, 420)
			d.walk(420, 470)
			b.late(2.8)
			d.end(472)
			b.late(0.3)
			b.appear(473.5, "cam1", "dog").walk(473.5, 500).still(500, 700).end(700)
			b.moved("cam1", 750, 755)
			b.appear(760, "cam2", "dog").walk(760, 800)
			return b.messages()
		},
		want: []string{
			"0.0 start 1 active cam1",
			"62.0 end 1",
			"62.0 start 2 active cam2",
			"130.0 end 2",
			"130.0 start 3 resting cam2",
			"420.0 end 3",
			"420.0 start 4 active cam2",
			"473.5 end 4",
			"473.5 start 5 active cam1",
			"510.0 end 5",
			"510.0 start 6 resting cam1",
			"760.0 end 6",
			"760.0 start 7 active cam2",
			"800.0 end 7",
		},
	},
	{
		// Three cameras: he tours them, with a gap seen on none; a bark
		// heard on two cameras is an episode on each; a camera outside the
		// session (cam9) counts for nothing, seen or heard; cam3 goes
		// offline while he rests on cam1, which has him, so his state stands.
		name: "three_cameras", cameras: []string{"cam1", "cam2", "cam3"}, stop: 600,
		build: func() []fixtureMsg {
			b := newBuilder([]string{"cam1", "cam2", "cam3", "cam9"}, "cam1", "cam2", "cam9")
			b.stats(600)
			b.quiet("cam1", 0, 600)
			b.quiet("cam2", 0, 600)
			b.appear(10, "cam1", "dog").walk(10, 60).end(62)
			b.appear(64, "cam2", "dog").walk(64, 120).end(122)
			b.sound("cam1", "bark", 140, 4, 1, -28)
			b.sound("cam2", "bark", 140.4, 4, 1, -41)
			b.appear(160, "cam9", "dog").walk(160, 190).end(192)
			b.sound("cam9", "bark", 170, 3, 1, -30)
			b.appear(200, "cam3", "dog").walk(200, 260).end(262)
			b.appear(265, "cam1", "dog").walk(265, 300).still(300, 600)
			b.offline("cam3", 330)
			return b.messages()
		},
		want: []string{
			"0.0 start 1 active cam1",
			"64.0 end 1",
			"64.0 start 2 active cam2",
			"140.0 heard 3 bark cam1 n=1 peak=-29.9 mean=-29.9",
			"140.4 heard 4 bark cam2 n=1 peak=-39.4 mean=-39.4",
			"122.0 end 2",
			"122.0 start 5 not_visible",
			"143.0 quiet 3 n=4 peak=-28.3 mean=-29.7",
			"143.4 quiet 4 n=4 peak=-39.4 mean=-41.0",
			"200.0 end 5",
			"200.0 start 6 active cam3",
			"265.0 end 6",
			"265.0 start 7 active cam1",
			"330.0 down 8 cam3 offline",
			"310.0 end 7",
			"310.0 start 9 resting cam1",
			"600.0 end 9",
			"600.0 up 8",
		},
		// The bark both cameras hear alerts once: cam2's is in the cooldown.
		alerts: []string{"142.0 alert cam1 from 140.0, decided 142.16", "142.4 alert cam2 from 140.4, decided 142.68, cooldown"},
	},
	{
		// One camera's bark alerts: one bark and two don't alert; barking
		// alerts at its third second, once; barking again 20 s later is a
		// new episode in the cooldown; barking after the cooldown alerts
		// again; so do three barks 8 s apart.
		name: "bark_alerts", cameras: []string{"cam1"}, stop: 800,
		build: func() []fixtureMsg {
			b := newBuilder([]string{"cam1"}, "cam1")
			b.stats(800)
			b.quiet("cam1", 0, 800)
			b.sound("cam1", "bark", 20, 1, 1, -30)
			b.sound("cam1", "bark", 40, 2, 1, -30)
			b.sound("cam1", "bark", 60, 10, 1, -25)
			b.sound("cam1", "bark", 90, 10, 1, -25)
			b.sound("cam1", "bark", 370, 10, 1, -25)
			b.sound("cam1", "bark", 700, 3, 8, -30)
			return b.messages()
		},
		want: []string{
			"20.0 heard 1 bark cam1 n=1 peak=-27.5 mean=-27.5",
			"0.0 start 2 not_visible",
			"20.0 quiet 1 n=1 peak=-27.5 mean=-27.5",
			"40.0 heard 3 bark cam1 n=1 peak=-27.4 mean=-27.4",
			"41.0 quiet 3 n=2 peak=-27.4 mean=-27.6",
			"60.0 heard 4 bark cam1 n=1 peak=-27.7 mean=-27.7",
			"69.0 quiet 4 n=10 peak=-22.1 mean=-24.6",
			"90.0 heard 5 bark cam1 n=1 peak=-22.1 mean=-22.1",
			"99.0 quiet 5 n=10 peak=-22.1 mean=-25.0",
			"370.0 heard 6 bark cam1 n=1 peak=-24.2 mean=-24.2",
			"379.0 quiet 6 n=10 peak=-22.0 mean=-24.5",
			"700.0 heard 7 bark cam1 n=1 peak=-30.6 mean=-30.6",
			"716.0 quiet 7 n=3 peak=-28.0 mean=-43.3",
			"800.0 end 2",
		},
		alerts: []string{
			"62.0 alert cam1 from 60.0, decided 62.29",
			"92.0 alert cam1 from 90.0, decided 92.16, cooldown",
			"372.0 alert cam1 from 370.0, decided 372.17",
			"716.0 alert cam1 from 700.0, decided 716.18",
		},
	},
	{
		// Two cameras hear him at once: one push. Later only cam2 hears
		// him, after the cooldown: a push from cam2.
		name: "two_camera_barks", cameras: []string{"cam1", "cam2"}, stop: 500,
		build: func() []fixtureMsg {
			b := newBuilder([]string{"cam1", "cam2"}, "cam1", "cam2")
			b.stats(500)
			b.quiet("cam1", 0, 500)
			b.quiet("cam2", 0, 500)
			b.sound("cam1", "bark", 30, 6, 1, -25)
			b.sound("cam2", "bark", 30.3, 6, 1, -38)
			b.sound("cam2", "bark", 340, 5, 1, -26)
			return b.messages()
		},
		want: []string{
			"0.0 start 1 not_visible",
			"30.0 heard 2 bark cam1 n=1 peak=-22.5 mean=-22.5",
			"30.3 heard 3 bark cam2 n=1 peak=-37.7 mean=-37.7",
			"35.0 quiet 2 n=6 peak=-22.1 mean=-23.7",
			"35.3 quiet 3 n=6 peak=-35.9 mean=-37.2",
			"340.0 heard 4 bark cam2 n=1 peak=-26.9 mean=-26.9",
			"344.0 quiet 4 n=5 peak=-23.1 mean=-26.0",
			"500.0 end 1",
		},
		alerts: []string{
			"32.0 alert cam1 from 30.0, decided 32.06",
			"32.3 alert cam2 from 30.3, decided 32.55, cooldown",
			"342.0 alert cam2 from 340.0, decided 342.08",
		},
	},
}

func init() {
	scenarios = append(scenarios,
		scenario{
			// One camera goes offline while he rests in front of it: no
			// data, never resting, from when Frigate reports it offline.
			// Back online, Frigate finds him again as a new object, which
			// starts out moving; the rest is dated from when he is still
			// again.
			name: "one_camera_offline", cameras: []string{"cam1"}, stop: 720,
			build: func() []fixtureMsg {
				b := newBuilder([]string{"cam1"})
				b.stats(720)
				b.appear(5, "cam1", "dog").walk(5, 60).still(60, 400)
				b.status("cam1", 420, "offline")
				b.status("cam1", 500, "online")
				b.appear(505, "cam1", "dog").still(505, 720)
				return b.messages()
			},
			want: []string{
				"0.0 start 1 active cam1",
				"70.0 end 1",
				"70.0 start 2 resting cam1",
				"420.0 down 3 cam1 offline",
				"420.0 end 2",
				"420.0 start 4 no_data",
				"500.0 up 3",
				"505.0 end 4",
				"505.0 start 5 active cam1",
				"515.0 end 5",
				"515.0 start 6 resting cam1",
				"720.0 end 6",
			},
		},
		scenario{
			// Two cameras: Frigate stops while he rests on cam2, which stops
			// every camera: no data. It starts again, republishing a stale
			// enabled/state ON that changes nothing; each camera works again
			// once it reports in, and he is found again on cam2.
			name: "frigate_restart", cameras: []string{"cam1", "cam2"}, stop: 700,
			build: func() []fixtureMsg {
				b := newBuilder([]string{"cam1", "cam2"})
				b.appear(10, "cam1", "dog").walk(10, 62).end(62)
				b.appear(64, "cam2", "dog").walk(64, 100).still(100, 400)
				b.frigateStops(400)
				b.frigateStarts(430)
				b.status("cam1", 440, "online")
				b.status("cam2", 452, "online")
				b.appear(455, "cam2", "dog").still(455, 700)
				return b.messages()
			},
			want: []string{
				"0.0 start 1 active cam1",
				"64.0 end 1",
				"64.0 start 2 active cam2",
				"110.0 end 2",
				"110.0 start 3 resting cam2",
				"400.0 down 4 cam1 frigate_down",
				"400.0 down 5 cam2 frigate_down",
				"400.0 end 3",
				"400.0 start 6 no_data",
				"440.0 up 4",
				"452.0 up 5",
				"455.0 end 6",
				"455.0 start 7 active cam2",
				"465.0 end 7",
				"465.0 start 8 resting cam2",
				"700.0 end 8",
			},
		},
	)
}

func TestReplay(t *testing.T) {
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			msgs := sc.fixture(t)
			got, alerts := replayAlerts(msgs, sc.cameras, sc.stop)
			checkChanges(t, got, sc)
			if lines := changeLines(got); !slices.Equal(lines, sc.want) {
				t.Errorf("got\n\t%s\nwant\n\t%s", strings.Join(lines, "\n\t"), strings.Join(sc.want, "\n\t"))
			}
			if !slices.Equal(alerts, sc.alerts) {
				t.Errorf("alerts\n\t%s\nwant\n\t%s", strings.Join(alerts, "\n\t"), strings.Join(sc.alerts, "\n\t"))
			}
		})
	}
}

// TestReplayOrder delays the messages that carry Frigate's own times by up
// to 1.4 s more, keeping each topic in order as MQTT does: within Lateness,
// the order in which topics arrive must not matter.
func TestReplayOrder(t *testing.T) {
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			msgs := sc.fixture(t)
			want := changeLines(replay(msgs, sc.cameras, sc.stop))
			for seed := uint32(1); seed <= 5; seed++ {
				if got := changeLines(replay(delay(msgs, seed), sc.cameras, sc.stop)); !slices.Equal(got, want) {
					t.Errorf("seed %d: got\n\t%s\nwant\n\t%s", seed, strings.Join(got, "\n\t"), strings.Join(want, "\n\t"))
				}
			}
		})
	}
}

// fixture reads the scenario's fixture, which must match what its builder
// writes. With -update, it writes it first.
func (sc scenario) fixture(t *testing.T) []fixtureMsg {
	t.Helper()
	path := filepath.Join("testdata", sc.name+".jsonl")
	built := encodeFixture(sc.build())
	if *update {
		if err := os.WriteFile(path, built, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, built) {
		t.Fatalf("%s doesn't match its scenario; run go test -run TestReplay -update", path)
	}
	msgs, err := decodeFixture(data)
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return msgs
}

// replay runs a session through the decoder and the engine as the hub does:
// messages are decoded as they arrive, and the engine advances every second.
func replay(msgs []fixtureMsg, cameras []string, stop float64) []engine.Change {
	out, _ := replayAlerts(msgs, cameras, stop)
	return out
}

// replayAlerts also gives each bark to the alert rule as it arrives, as the
// hub does.
func replayAlerts(msgs []fixtureMsg, cameras []string, stop float64) ([]engine.Change, []string) {
	sorter := frigate.NewSorter(cameras, nil)
	var d Decoder
	e := engine.New()
	e.Start(t0, replaySettings, cameras)
	var rule alert.Rule
	rule.Start(t0, alertSettings, cameras)
	var alerts []string
	end := time.Duration(stop * float64(time.Second))
	var clock time.Duration
	var out []engine.Change
	advance := func(to time.Duration) {
		for clock+time.Second <= to {
			clock += time.Second
			out = append(out, e.Advance(t0.Add(clock))...)
		}
	}
	for _, m := range msgs {
		at := time.Duration(m.Ms) * time.Millisecond
		if at > end {
			break
		}
		advance(at)
		p := m.payload()
		for _, in := range d.Decode(t0.Add(at), sorter.Sort(m.Topic, p), m.Retained, p) {
			e.Add(in)
			if in.Kind != engine.SoundHeard || in.Sound != engine.Bark {
				continue
			}
			if a, ok := rule.Heard(in.Camera, in.At); ok {
				line := fmt.Sprintf("%.1f alert %s from %.1f, decided %.2f", a.At.Sub(t0).Seconds(), a.Camera,
					a.RunStart.Sub(t0).Seconds(), at.Seconds())
				if a.Cooldown {
					line += ", cooldown"
				}
				alerts = append(alerts, line)
			}
		}
	}
	advance(end)
	return append(out, e.Stop(t0.Add(end))...), alerts
}

// delay returns the messages with those on frigate/events and
// frigate/audio_detections delayed by a pseudo-random 0 to 1.4 s, each
// topic kept in order.
func delay(msgs []fixtureMsg, seed uint32) []fixtureMsg {
	out := slices.Clone(msgs)
	last := map[string]int64{}
	for i, m := range out {
		if m.Topic != "frigate/events" && m.Topic != "frigate/audio_detections" {
			continue
		}
		seed = seed*1664525 + 1013904223
		ms := m.Ms + int64(seed>>8)%1400
		ms = max(ms, last[m.Topic])
		out[i].Ms, last[m.Topic] = ms, ms
	}
	slices.SortStableFunc(out, func(x, y fixtureMsg) int { return cmp.Compare(x.Ms, y.Ms) })
	return out
}

func changeLines(cs []engine.Change) []string {
	var out []string
	for _, c := range cs {
		s := fmt.Sprintf("%.1f ", c.At.Sub(t0).Seconds())
		switch c.Kind {
		case engine.PeriodStarted:
			s += strings.TrimSpace(fmt.Sprintf("start %d %s %s", c.Ref, c.State, c.Camera))
		case engine.PeriodEnded:
			s += fmt.Sprintf("end %d", c.Ref)
		case engine.EpisodeStarted:
			s += fmt.Sprintf("heard %d %s %s n=%d%s", c.Ref, c.Sound, c.Camera, c.Detections, loudness(c))
		case engine.EpisodeEnded:
			s += fmt.Sprintf("quiet %d n=%d%s", c.Ref, c.Detections, loudness(c))
		case engine.OutageStarted:
			s += fmt.Sprintf("down %d %s %s", c.Ref, c.Camera, c.Cause)
		case engine.OutageEnded:
			s += fmt.Sprintf("up %d", c.Ref)
		}
		out = append(out, s)
	}
	return out
}

func loudness(c engine.Change) string {
	if c.PeakDBFS == nil {
		return ""
	}
	return fmt.Sprintf(" peak=%.1f mean=%.1f", *c.PeakDBFS, *c.MeanDBFS)
}

// checkChanges checks what must hold for any session: periods follow one
// another without gaps or overlaps from start to stop, each with a state and
// a camera of the session where he is visible; each episode ends once, after
// it starts, on a camera of the session, with at least one detection, and
// starts more than the sound gap after the last one of its kind ended; each
// outage has a cause and ends once.
func checkChanges(t *testing.T, cs []engine.Change, sc scenario) {
	t.Helper()
	end := t0.Add(time.Duration(sc.stop * float64(time.Second)))
	var open engine.Change // the open period's start
	periodEnd := t0
	type episode struct {
		start engine.Change
		ended bool
	}
	episodes, outages := map[int64]*episode{}, map[int64]*episode{}
	lastQuiet := map[string]time.Time{}
	for _, c := range cs {
		switch c.Kind {
		case engine.PeriodStarted:
			switch {
			case open.Ref != 0:
				t.Errorf("period %d starts while %d is open", c.Ref, open.Ref)
			case !c.At.Equal(periodEnd):
				t.Errorf("period %d starts at %s, not where the last ended (%s)", c.Ref, c.At.Sub(t0), periodEnd.Sub(t0))
			case (c.State == engine.NotVisible || c.State == engine.NoData) != (c.Camera == ""),
				c.Camera != "" && !slices.Contains(sc.cameras, c.Camera):
				t.Errorf("period %d: %s on %q", c.Ref, c.State, c.Camera)
			}
			open = c
		case engine.PeriodEnded:
			if c.Ref != open.Ref || c.At.Before(open.At) {
				t.Errorf("period %d ends at %s; open: %d from %s", c.Ref, c.At.Sub(t0), open.Ref, open.At.Sub(t0))
			}
			open, periodEnd = engine.Change{}, c.At
		case engine.EpisodeStarted:
			key := c.Camera + " " + string(c.Sound)
			if episodes[c.Ref] != nil || !slices.Contains(sc.cameras, c.Camera) || c.Detections != 1 ||
				!lastQuiet[key].IsZero() && c.At.Sub(lastQuiet[key]) <= replaySettings.SoundGap {
				t.Errorf("episode %d starts: %+v", c.Ref, c)
			}
			episodes[c.Ref] = &episode{start: c}
		case engine.EpisodeEnded:
			ep := episodes[c.Ref]
			if ep == nil || ep.ended || c.At.Before(ep.start.At) || c.Detections < 1 {
				t.Errorf("episode %d ends: %+v", c.Ref, c)
				continue
			}
			ep.ended = true
			lastQuiet[ep.start.Camera+" "+string(ep.start.Sound)] = c.At
		case engine.OutageStarted:
			if outages[c.Ref] != nil || !slices.Contains(sc.cameras, c.Camera) || c.Cause == "" {
				t.Errorf("outage %d starts: %+v", c.Ref, c)
			}
			outages[c.Ref] = &episode{start: c}
		case engine.OutageEnded:
			o := outages[c.Ref]
			if o == nil || o.ended || c.At.Before(o.start.At) {
				t.Errorf("outage %d ends: %+v", c.Ref, c)
				continue
			}
			o.ended = true
		}
	}
	if open.Ref != 0 || !periodEnd.Equal(end) {
		t.Errorf("periods end at %s, open %d; want all ended at %s", periodEnd.Sub(t0), open.Ref, end.Sub(t0))
	}
	for ref, ep := range episodes {
		if !ep.ended {
			t.Errorf("episode %d never ends", ref)
		}
	}
	for ref, o := range outages {
		if !o.ended {
			t.Errorf("outage %d never ends", ref)
		}
	}
}
