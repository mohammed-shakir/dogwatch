package app

import (
	"context"
	"io"
	"net/http"
	"sync"

	"dogwatch/hub/internal/store"
	"dogwatch/hub/internal/web"
)

// maxViewers is how many streams may play at once: one per session, and room
// for each of two people's phone and one more device.
const maxViewers = 4

// streamSource opens a go2rtc stream; frigate.Live in the hub.
type streamSource interface {
	Stream(ctx context.Context, name string) (contentType string, body io.ReadCloser, err error)
}

// viewers are the live streams playing now. A stream may start only while
// monitoring is confirmed on, no request for off is waiting for the switch,
// and the hub isn't stopping. That check and the stream's registration share one lock, so no
// stream starts after a turn-off has closed the others.
type viewers struct {
	src streamSource

	mu       sync.Mutex
	cameras  map[int64]store.Camera // what may be watched; nil unless monitoring is confirmed on
	offAsked int                    // requests for off the switch hasn't handled yet
	shut     bool                   // the hub is stopping
	open     map[*viewer]bool
}

type viewer struct {
	user, session, camera int64
	cancel                context.CancelFunc
}

func newViewers(src streamSource) *viewers {
	return &viewers{src: src, open: map[*viewer]bool{}}
}

// allow sets the cameras that may be watched: the session's cameras while
// monitoring is confirmed on, nil otherwise. Streams of cameras no longer
// allowed close.
func (v *viewers) allow(cams []store.Camera) {
	if v == nil {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if cams == nil {
		v.cameras = nil
	} else {
		v.cameras = map[int64]store.Camera{}
		for _, c := range cams {
			v.cameras[c.ID] = c
		}
	}
	v.closeWhere(func(w *viewer) bool { _, ok := v.cameras[w.camera]; return !ok })
}

// beginOff closes every stream and refuses new ones, as someone asks for
// off. It runs on the asker's goroutine, before the switch takes the request,
// so it never waits for the switch. Each call is matched by one endOff.
func (v *viewers) beginOff() {
	if v == nil {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.offAsked++
	v.closeWhere(func(*viewer) bool { return true })
}

// endOff ends beginOff's refusal once the switch has handled the request, or
// it never reached the switch. By then allow says who may watch.
func (v *viewers) endOff() {
	if v == nil {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.offAsked--
}

// shutdown closes every stream for good, as the hub stops.
func (v *viewers) shutdown() {
	if v == nil {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.shut = true
	v.closeWhere(func(*viewer) bool { return true })
}

func (v *viewers) CloseSession(session int64) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.closeWhere(func(w *viewer) bool { return w.session == session })
}

func (v *viewers) CloseUser(user, except int64) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.closeWhere(func(w *viewer) bool { return w.user == user && w.session != except })
}

// closeWhere cancels the streams that match; their handlers end on their own.
// The caller holds the lock.
func (v *viewers) closeWhere(match func(*viewer) bool) {
	for w := range v.open {
		if match(w) {
			w.cancel()
			delete(v.open, w)
		}
	}
}

func (v *viewers) remove(w *viewer) {
	v.mu.Lock()
	defer v.mu.Unlock()
	delete(v.open, w)
}

// Open starts a camera's stream for a session. A session plays one stream at
// a time, so a new one replaces the last.
func (v *viewers) Open(ctx context.Context, user, session, camera int64) (*web.LiveStream, error) {
	v.mu.Lock()
	cam, ok := v.cameras[camera]
	switch {
	case v.shut:
		v.mu.Unlock()
		return nil, web.StreamRefusal{Status: http.StatusServiceUnavailable, Message: "The hub is restarting. Try again in a minute."}
	case v.offAsked > 0 || v.cameras == nil:
		v.mu.Unlock()
		return nil, web.StreamRefusal{Status: http.StatusConflict, Message: "Live video plays only while monitoring is on."}
	case !ok:
		v.mu.Unlock()
		return nil, web.StreamRefusal{Status: http.StatusNotFound, Message: "That camera isn't being watched."}
	}
	v.closeWhere(func(w *viewer) bool { return w.session == session })
	if len(v.open) >= maxViewers {
		v.mu.Unlock()
		return nil, web.StreamRefusal{Status: http.StatusTooManyRequests,
			Message: "Live video is playing on too many devices. Stop one, then try again."}
	}
	ctx, cancel := context.WithCancel(ctx)
	w := &viewer{user: user, session: session, camera: camera, cancel: cancel}
	v.open[w] = true
	v.mu.Unlock()

	contentType, body, err := v.src.Stream(ctx, cam.Stream)
	if err != nil {
		cancel()
		v.remove(w)
		return nil, err
	}
	var once sync.Once
	return &web.LiveStream{Type: contentType, Body: body, Close: func() {
		once.Do(func() {
			cancel()
			body.Close()
			v.remove(w)
		})
	}}, nil
}
