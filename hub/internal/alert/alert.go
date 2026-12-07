// Package alert decides when barking alerts. Like the engine, it is pure
// logic with no I/O. It takes each bark detection as it arrives, not after
// the engine's reorder window, so the push can go out within seconds.
package alert

import "time"

// Settings are the alert's thresholds, all settings in the database.
type Settings struct {
	// Barking heard this long in one run alerts. Frigate scores about a
	// second of sound at a time, so each detection counts as a second.
	After time.Duration
	// After an alert, no other pushes for this long, from any camera: there
	// is one dog.
	Cooldown time.Duration
	// No detection for this long ends a run, as it ends a sound episode.
	Gap time.Duration
}

// Decision is an alert: barking on a camera that has gone on long enough.
type Decision struct {
	Camera   string
	At       time.Time // Frigate's time of the detection that decided it
	RunStart time.Time // Frigate's time of the run's first detection
	// Within the cooldown of the last alert: it is recorded, not pushed.
	Cooldown bool
}

// Rule follows the bark detections of a monitoring session.
type Rule struct {
	on      bool
	set     Settings
	start   time.Time
	cameras map[string]*run
	pushed  time.Time // the last alert outside a cooldown; zero if none
}

type run struct {
	start, last time.Time
	hits        int
	decided     bool
}

// Start begins a session over the cameras named. Detections from any other
// camera, or from before at, are ignored, as the engine ignores them.
func (r *Rule) Start(at time.Time, set Settings, cameras []string) {
	*r = Rule{on: true, set: set, start: at, cameras: map[string]*run{}}
	for _, c := range cameras {
		r.cameras[c] = nil
	}
}

// Stop ends the session: nothing alerts until the next starts.
func (r *Rule) Stop() { *r = Rule{} }

// Heard takes one bark detection on a camera, at Frigate's time. It returns
// a decision when this detection makes its run long enough; a run decides
// once.
func (r *Rule) Heard(camera string, at time.Time) (Decision, bool) {
	ru, ok := r.cameras[camera]
	if !r.on || !ok || at.Before(r.start) {
		return Decision{}, false
	}
	// A detection that arrives out of order belongs to the run it falls in.
	if ru == nil || at.Sub(ru.last) > r.set.Gap {
		ru = &run{start: at, last: at}
		r.cameras[camera] = ru
	}
	ru.hits++
	if at.After(ru.last) {
		ru.last = at
	}
	// The engine starts the sound's episode at its earliest detection; the
	// alert links to the episode that starts within its run.
	if at.Before(ru.start) {
		ru.start = at
	}
	if ru.decided || time.Duration(ru.hits)*time.Second < r.set.After {
		return Decision{}, false
	}
	ru.decided = true
	d := Decision{Camera: camera, At: at, RunStart: ru.start}
	if !r.pushed.IsZero() && at.Sub(r.pushed) < r.set.Cooldown {
		d.Cooldown = true
	} else {
		r.pushed = at
	}
	return d, true
}
