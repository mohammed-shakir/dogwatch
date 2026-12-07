package app

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"dogwatch/hub/internal/engine"
	"dogwatch/hub/internal/push"
)

// outageRun is a session over cam1 and cam2, with the inputs given at their
// times, advanced second by second to the end. It returns the notices, each
// with its time in seconds after t0.
type outageRun struct {
	t      *testing.T
	a      *activity
	dir    string
	notes  []string
	inputs map[float64][]engine.Input
}

func newOutageRun(t *testing.T, down ...string) *outageRun {
	st, dir := newActivityStore(t, "cam1", "cam2")
	r := &outageRun{t: t, a: newActivity(st), dir: dir, inputs: map[float64][]engine.Input{}}
	r.a.outages.notify = func(m push.Message) { r.notes = append(r.notes, m.Body) }
	r.a.startWith(context.Background(), t0, 0, []string{"cam1", "cam2"}, down)
	return r
}

func (r *outageRun) down(s float64, cam string, cause engine.Cause) *outageRun {
	r.inputs[s] = append(r.inputs[s], engine.Input{Kind: engine.Coverage, At: sec(s), Camera: cam, Cause: cause})
	return r
}

func (r *outageRun) up(s float64, cam string) *outageRun { return r.down(s, cam, "") }

// run advances second by second, and returns the notices with the second
// they went out.
func (r *outageRun) run(from, end float64) []string {
	ctx := context.Background()
	var out []string
	for s := from; s <= end; s++ {
		for _, in := range r.inputs[s] {
			r.a.eng.Add(in)
		}
		n := len(r.notes)
		r.a.advance(ctx, sec(s))
		for _, text := range r.notes[n:] {
			out = append(out, fmt.Sprintf("%g %s", s, text))
		}
	}
	return out
}

func (r *outageRun) check(got []string, want ...string) {
	r.t.Helper()
	if !slices.Equal(got, want) {
		r.t.Errorf("notices:\n  %s\nwant\n  %s", strings.Join(got, "\n  "), strings.Join(want, "\n  "))
	}
	if events := queryDir(r.t, r.dir, "SELECT detail FROM system_event WHERE kind = 'outage_notice' ORDER BY id"); len(events) != len(want) {
		r.t.Errorf("%d notices stored as system events, want %d", len(events), len(want))
	} else {
		for i, w := range want {
			if _, text, _ := strings.Cut(w, " "); events[i] != text {
				r.t.Errorf("event %d: %q, want %q", i, events[i], text)
			}
		}
	}
}

// The engine settles inputs after its 3-second reorder window, so a notice
// goes out 3 s after the outage has lasted 2 minutes.
func TestOutageNoticeAfterTwoMinutes(t *testing.T) {
	r := newOutageRun(t).down(10, "cam2", engine.CameraOffline).up(200, "cam2")
	r.check(r.run(0, 220), "133 No picture from Room cam2 for 2 minutes.", "203 Room cam2 has a picture again.")
}

func TestShortOutageTellsNothing(t *testing.T) {
	r := newOutageRun(t).down(10, "cam2", engine.CameraOffline).up(129, "cam2")
	r.check(r.run(0, 300))
}

// Frigate down is every camera, in one notice, and it is back once every
// camera is.
func TestFrigateDownIsOneNotice(t *testing.T) {
	r := newOutageRun(t).down(10, "", engine.FrigateDown).up(200, "cam1").up(215, "cam2")
	r.check(r.run(0, 230), "133 No picture from any camera for 2 minutes: Frigate isn't running.",
		"218 Every camera has a picture again.")
}

func TestBrokerDown(t *testing.T) {
	r := newOutageRun(t).down(10, "", engine.BrokerDown)
	r.check(r.run(0, 140), "133 No picture from any camera for 2 minutes: the hub can't reach the message broker.")
}

func TestOutagesTogetherShareANotice(t *testing.T) {
	r := newOutageRun(t).down(10, "cam1", engine.CameraOffline).down(10, "cam2", engine.CameraOffline).
		up(200, "cam1").up(210, "cam2")
	r.check(r.run(0, 220), "133 No picture from Room cam1 and Room cam2 for 2 minutes.",
		"213 Room cam1 and Room cam2 have a picture again.")
}

// A camera the turn-on notice named gets no notice for that outage, but its
// return is told; a later outage is told as usual.
func TestNamedAtTurnOn(t *testing.T) {
	r := newOutageRun(t, "cam2").up(150, "cam2").down(160, "cam2", engine.CameraOffline)
	r.check(r.run(0, 290), "153 Room cam2 has a picture again.", "283 No picture from Room cam2 for 2 minutes.")
}

// Turning monitoring off isn't a camera coming back.
func TestOffEndsOutagesQuietly(t *testing.T) {
	r := newOutageRun(t).down(10, "cam2", engine.CameraOffline)
	got := r.run(0, 140)
	r.a.stopNow(context.Background(), sec(150))
	got = append(got, r.run(160, 400)...)
	r.check(got, "133 No picture from Room cam2 for 2 minutes.")
}

func TestOutageNoticeSetting(t *testing.T) {
	st, _ := newActivityStore(t, "cam1")
	if err := st.SetSetting(context.Background(), t0, "outage_notice_after_s", 90, 0); err != nil {
		t.Fatal(err)
	}
	a := newActivity(st)
	var notes []string
	a.outages.notify = func(m push.Message) { notes = append(notes, m.Body) }
	a.startWith(context.Background(), t0, 0, []string{"cam1"}, nil)
	a.eng.Add(engine.Input{Kind: engine.Coverage, At: sec(10), Camera: "cam1", Cause: engine.CameraOffline})
	for s := 0.0; s <= 110; s++ {
		a.advance(context.Background(), sec(s))
	}
	if !slices.Equal(notes, []string{"No picture from Room cam1 for 90 seconds."}) {
		t.Errorf("notices %q", notes)
	}
}
