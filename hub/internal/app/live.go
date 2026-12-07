package app

import (
	"reflect"
	"slices"
	"sync"

	"dogwatch/hub/internal/web"
)

// liveFeed hands the Live view to the pages showing it. Each subscriber's
// channel holds only the latest view, so one that falls behind skips the
// views in between and never holds up the others.
type liveFeed struct {
	mu     sync.Mutex
	view   web.LiveView
	subs   map[chan web.LiveView]bool
	closed bool
}

func newLiveFeed() *liveFeed { return &liveFeed{subs: map[chan web.LiveView]bool{}} }

func (f *liveFeed) Live() web.LiveView {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.view
}

func (f *liveFeed) Subscribe() (<-chan web.LiveView, func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ch := make(chan web.LiveView, 1)
	if f.closed {
		close(ch)
		return ch, func() {}
	}
	f.subs[ch] = true
	return ch, func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.subs[ch] {
			delete(f.subs, ch)
			close(ch)
		}
	}
}

// update changes the view, and sends it to every subscriber if it changed.
// The activity loop and the monitoring switch each change their own fields.
func (f *liveFeed) update(change func(*web.LiveView)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v := f.view
	v.Sounds, v.Down, v.Cameras = slices.Clone(v.Sounds), slices.Clone(v.Down), slices.Clone(v.Cameras)
	change(&v)
	if reflect.DeepEqual(v, f.view) {
		return
	}
	f.view = v
	for ch := range f.subs {
		select {
		case <-ch:
		default:
		}
		ch <- v
	}
}

// close ends every subscription, as the hub shuts down.
func (f *liveFeed) close() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
	for ch := range f.subs {
		delete(f.subs, ch)
		close(ch)
	}
}
