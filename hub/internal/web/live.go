package web

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"time"
)

// keepAlive is how often a quiet stream is written to, so connections stay
// open and a session that ended is noticed. Tests shorten it.
var keepAlive = 20 * time.Second

// writeWait is how long a write may take before the client counts as gone.
const writeWait = 10 * time.Second

// LiveView is what the Live screen shows.
type LiveView struct {
	Monitoring string    // off, turning_on, on, or turning_off; empty means off
	Problem    string    // why a switch hasn't happened yet, or what went wrong since
	State      string    // not_visible, resting, active, or no_data; empty until the first is decided
	Room       string    // where he is; empty when not visible
	Since      time.Time // when the state began
	Sounds     []LiveSound
	Down       []string     // the rooms of the cameras not working
	Cameras    []LiveCamera // what can be watched: the session's cameras while monitoring is on
}

// LiveCamera is a camera the Live screen can play.
type LiveCamera struct {
	ID   int64
	Name string
}

// LiveSound is a sound being heard now.
type LiveSound struct {
	Sound string // bark, whine, or howl
	Room  string
	Since time.Time
}

// Live gives the Live view as it is now, and as it changes. A subscriber's
// channel has the latest view; it is closed when the hub shuts down.
type Live interface {
	Live() LiveView
	Subscribe() (updates <-chan LiveView, cancel func())
}

func (s *server) liveView() LiveView {
	if s.live == nil {
		return LiveView{}
	}
	return s.live.Live()
}

// updates streams the Live view's changes as server-sent events. Each event
// is a swap: the id of an element on the page and the HTML to replace it
// with. The first event is the view as it is now.
func (s *server) updates(w http.ResponseWriter, r *http.Request, _ auth) {
	if s.live == nil {
		// Tells EventSource not to reconnect.
		w.WriteHeader(http.StatusNoContent)
		return
	}
	ch, cancel := s.live.Subscribe()
	defer cancel()
	rc := http.NewResponseController(w)
	write := func(text string) bool {
		if rc.SetWriteDeadline(time.Now().Add(writeWait)) != nil {
			return false
		}
		if _, err := fmt.Fprint(w, text); err != nil {
			return false
		}
		return rc.Flush() == nil
	}
	swap := func(v LiveView) bool {
		var b bytes.Buffer
		if err := s.fragments.ExecuteTemplate(&b, "live", v); err != nil {
			slog.Error("rendering the live view failed", "err", err)
			return false
		}
		data, err := json.Marshal(struct {
			ID   string `json:"id"`
			HTML string `json:"html"`
		}{"live", b.String()})
		return err == nil && write("event: swap\ndata: "+string(data)+"\n\n")
	}
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	if !swap(s.live.Live()) {
		return
	}
	t := time.NewTicker(keepAlive)
	defer t.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case v, ok := <-ch:
			if !ok || !swap(v) {
				return
			}
		case <-t.C:
			if _, ok := s.current(w, r); !ok || !write(": keep-alive\n\n") {
				return
			}
		}
	}
}

var stateNames = map[string]string{"not_visible": "Not visible", "resting": "Resting", "active": "Active", "no_data": "No data"}

var soundNames = map[string]string{"bark": "Barking", "whine": "Whining", "howl": "Howling"}
