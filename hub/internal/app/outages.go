package app

import (
	"fmt"
	"slices"
	"time"

	"dogwatch/hub/internal/engine"
	"dogwatch/hub/internal/push"
	"dogwatch/hub/internal/store"
)

// outageNotices tells both phones when a camera has had no picture for a
// while during monitoring, and once more when it is back, if they were told.
// Outages that cross the threshold together share a notice; with Frigate or
// the broker down, every camera's do. Only the activity loop uses it.
type outageNotices struct {
	after  time.Duration
	notify func(push.Message)
	record func(at time.Time, text string)
	rooms  map[string]string

	open  map[int64]*outage // by the engine's ref
	named *outageGroup      // cameras the turn-on notice already named
}

type outage struct {
	camera string
	start  time.Time
	cause  engine.Cause
	group  *outageGroup // the notice that named it; nil until one does
}

// outageGroup is the cameras one notice named and still without a picture.
type outageGroup struct {
	down  map[string]bool
	every bool // Frigate or the broker was down: every camera
	rooms []string
}

// begin starts watching a session. The cameras the turn-on notice named as
// having no picture get no second notice for that outage, but their return
// is told.
func (o *outageNotices) begin(after time.Duration, rooms map[string]string, named []string) {
	o.after, o.rooms, o.open, o.named = after, rooms, map[int64]*outage{}, nil
	if len(named) > 0 {
		o.named = &outageGroup{down: map[string]bool{}}
		for _, c := range named {
			o.named.down[c] = true
			o.named.rooms = append(o.named.rooms, o.room(c))
		}
	}
}

// end stops watching: when monitoring stops, nothing comes back.
func (o *outageNotices) end() { o.open, o.named = nil, nil }

func (o *outageNotices) observe(at time.Time, c engine.Change) {
	if o.open == nil {
		return
	}
	switch c.Kind {
	case engine.OutageStarted:
		out := &outage{camera: c.Camera, start: c.At, cause: c.Cause}
		if o.named != nil && o.named.down[c.Camera] {
			out.group = o.named
		}
		o.open[c.Ref] = out
	case engine.OutageEnded:
		out := o.open[c.Ref]
		delete(o.open, c.Ref)
		if out == nil || out.group == nil {
			return
		}
		g := out.group
		delete(g.down, out.camera)
		if len(g.down) > 0 {
			return
		}
		if g == o.named {
			o.named = nil
		}
		text := "Every camera has a picture again."
		switch {
		case !g.every && len(g.rooms) == 1:
			text = g.rooms[0] + " has a picture again."
		case !g.every:
			text = roomList(g.rooms) + " have a picture again."
		}
		o.tell(at, text)
	}
}

// check tells of the outages that have just lasted long enough.
func (o *outageNotices) check(now time.Time) {
	groups := map[engine.Cause]*outageGroup{}
	var refs []int64
	for ref, out := range o.open {
		if out.group == nil && now.Sub(out.start) >= o.after {
			refs = append(refs, ref)
		}
	}
	slices.Sort(refs) // the engine's order: rooms in a steady order
	var causes []engine.Cause
	for _, ref := range refs {
		out := o.open[ref]
		g := groups[out.cause]
		if g == nil {
			g = &outageGroup{down: map[string]bool{}, every: out.cause != engine.CameraOffline}
			groups[out.cause] = g
			causes = append(causes, out.cause)
		}
		g.down[out.camera] = true
		g.rooms = append(g.rooms, o.room(out.camera))
		out.group = g
	}
	for _, cause := range causes {
		g := groups[cause]
		var text string
		switch cause {
		case engine.FrigateDown:
			text = fmt.Sprintf("No picture from any camera for %s: Frigate isn't running.", duration(o.after))
		case engine.BrokerDown:
			text = fmt.Sprintf("No picture from any camera for %s: the hub can't reach the message broker.", duration(o.after))
		default:
			text = fmt.Sprintf("No picture from %s for %s.", roomList(g.rooms), duration(o.after))
		}
		o.tell(now, text)
	}
}

func (o *outageNotices) tell(at time.Time, text string) {
	o.record(at, text)
	o.notify(notice(text))
}

func (o *outageNotices) room(camera string) string {
	if r := o.rooms[camera]; r != "" {
		return r
	}
	return camera
}

func roomList(names []string) string {
	cams := make([]store.Camera, len(names))
	for i, n := range names {
		cams[i] = store.Camera{Room: n}
	}
	return rooms(cams)
}

// duration says a threshold in words: "2 minutes", "90 seconds".
func duration(d time.Duration) string {
	s := int64(d / time.Second)
	switch {
	case s == 60:
		return "1 minute"
	case s%60 == 0:
		return fmt.Sprintf("%d minutes", s/60)
	case s == 1:
		return "1 second"
	}
	return fmt.Sprintf("%d seconds", s)
}
