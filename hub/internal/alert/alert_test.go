package alert

import (
	"fmt"
	"slices"
	"testing"
	"time"
)

var t0 = time.Date(2000, 1, 3, 12, 0, 0, 0, time.UTC)

func sec(s float64) time.Time { return t0.Add(time.Duration(s * float64(time.Second))) }

var defaults = Settings{After: 3 * time.Second, Cooldown: 300 * time.Second, Gap: 10 * time.Second}

type hit struct {
	cam string
	at  float64
}

func hits(cam string, from float64, n int, every float64) []hit {
	var out []hit
	for i := range n {
		out = append(out, hit{cam, from + float64(i)*every})
	}
	return out
}

func decide(set Settings, cameras []string, hs ...[]hit) []string {
	var r Rule
	r.Start(t0, set, cameras)
	var out []string
	for _, h := range slices.Concat(hs...) {
		if d, ok := r.Heard(h.cam, sec(h.at)); ok {
			s := fmt.Sprintf("%g %s from %g", d.At.Sub(t0).Seconds(), d.Camera, d.RunStart.Sub(t0).Seconds())
			if d.Cooldown {
				s += " cooldown"
			}
			out = append(out, s)
		}
	}
	return out
}

func TestRule(t *testing.T) {
	cams := []string{"cam1", "cam2"}
	for _, tc := range []struct {
		name string
		hits [][]hit
		want []string
	}{
		{"one bark", [][]hit{hits("cam1", 10, 1, 1)}, nil},
		{"two barks", [][]hit{hits("cam1", 10, 2, 1)}, nil},
		{"the third second alerts, once", [][]hit{hits("cam1", 10, 10, 1)}, []string{"12 cam1 from 10"}},
		{"barks 10 s apart are one run", [][]hit{hits("cam1", 10, 3, 10)}, []string{"30 cam1 from 10"}},
		{"barks 11 s apart never are", [][]hit{hits("cam1", 10, 5, 11)}, nil},
		{"a second run in the cooldown", [][]hit{hits("cam1", 10, 10, 1), hits("cam1", 40, 10, 1)},
			[]string{"12 cam1 from 10", "42 cam1 from 40 cooldown"}},
		{"a run after the cooldown", [][]hit{hits("cam1", 10, 10, 1), hits("cam1", 310, 5, 1)},
			[]string{"12 cam1 from 10", "312 cam1 from 310"}},
		{"just inside the cooldown", [][]hit{hits("cam1", 10, 3, 1), hits("cam1", 309, 3, 1)},
			[]string{"12 cam1 from 10", "311 cam1 from 309 cooldown"}},
		// A cooldown alert doesn't extend the cooldown.
		{"cooldown counts from the pushed alert", [][]hit{hits("cam1", 10, 3, 1), hits("cam1", 200, 3, 1), hits("cam1", 320, 3, 1)},
			[]string{"12 cam1 from 10", "202 cam1 from 200 cooldown", "322 cam1 from 320"}},
		{"one cooldown for every camera", [][]hit{hits("cam1", 10, 3, 1), hits("cam2", 11, 3, 1)},
			[]string{"12 cam1 from 10", "13 cam2 from 11 cooldown"}},
		{"runs are per camera", [][]hit{{{"cam1", 10}, {"cam2", 11}, {"cam1", 12}, {"cam2", 13}}}, nil},
		{"other cameras are ignored", [][]hit{hits("cam9", 10, 5, 1)}, nil},
		{"before the session is ignored", [][]hit{hits("cam1", -2, 5, 1)}, []string{"2 cam1 from 0"}},
		{"out of order counts in its run", [][]hit{{{"cam1", 10}, {"cam1", 12}, {"cam1", 11}}}, []string{"11 cam1 from 10"}},
		{"an earlier detection starts the run earlier", [][]hit{{{"cam1", 11}, {"cam1", 12}, {"cam1", 10}}}, []string{"10 cam1 from 10"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := decide(defaults, cams, tc.hits...); !slices.Equal(got, tc.want) {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestSettings(t *testing.T) {
	set := Settings{After: 5 * time.Second, Cooldown: time.Minute, Gap: 3 * time.Second}
	got := decide(set, []string{"cam1"}, hits("cam1", 0, 4, 1), hits("cam1", 10, 5, 2), hits("cam1", 40, 5, 1), hits("cam1", 80, 5, 1))
	want := []string{"18 cam1 from 10", "44 cam1 from 40 cooldown", "84 cam1 from 80"}
	if !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestStop(t *testing.T) {
	var r Rule
	r.Start(t0, defaults, []string{"cam1"})
	r.Heard("cam1", sec(1))
	r.Heard("cam1", sec(2))
	r.Stop()
	if d, ok := r.Heard("cam1", sec(3)); ok {
		t.Errorf("stopped, yet %+v", d)
	}
	// A new session starts afresh: no run, no cooldown.
	r.Start(sec(10), defaults, []string{"cam1"})
	r.Heard("cam1", sec(11))
	r.Heard("cam1", sec(12))
	if _, ok := r.Heard("cam1", sec(13)); !ok {
		t.Error("no alert in the new session")
	}
}
