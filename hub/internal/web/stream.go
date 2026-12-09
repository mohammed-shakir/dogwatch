package web

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"dogwatch/hub/internal/store"
)

// Streams opens the cameras' live streams and closes them when they must
// end.
type Streams interface {
	// Open starts a camera's live stream for a session. The stream ends when
	// ctx does, when Close is called, or when the hub ends it; then its Body
	// returns an error. A refusal is a StreamRefusal.
	Open(ctx context.Context, user, session, camera int64) (*LiveStream, error)
	CloseSession(session int64)
	// CloseUser closes a person's streams but the one session's.
	CloseUser(user, except int64)
}

// LiveStream is a camera's live video as it arrives.
type LiveStream struct {
	Type  string    // fragmented MP4, with its codecs
	Body  io.Reader // fails once the stream has ended
	Close func()    // ends the stream; safe to call more than once, from any goroutine
}

// StreamRefusal is a stream that won't start, with words for the person who
// asked.
type StreamRefusal struct {
	Status  int
	Message string
}

func (r StreamRefusal) Error() string { return r.Message }

// streamCheckEvery is how often a playing stream checks that its session
// still holds, which notices one ended elsewhere. Tests shorten it.
var streamCheckEvery = 20 * time.Second

// streamWriteWait is how long a write to the phone may take before the
// phone counts as gone. Tests shorten it.
var streamWriteWait = writeWait

// liveStream plays a camera for the Live screen's player. It answers the
// player, not a page: a refusal is a status with a sentence, never a
// redirect. It touches nothing in the database, so watching leaves no trace
// there, and it logs nothing.
func (s *server) liveStream(w http.ResponseWriter, r *http.Request) {
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" && site != "same-origin" {
		http.Error(w, "Live video plays only in the app.", http.StatusForbidden)
		return
	}
	c, err := r.Cookie(cookieName)
	if err != nil {
		http.Error(w, "Log in again to watch.", http.StatusUnauthorized)
		return
	}
	a, err := s.session(r.Context(), c.Value)
	if errors.Is(err, store.ErrNotFound) {
		http.Error(w, "Log in again to watch.", http.StatusUnauthorized)
		return
	} else if err != nil {
		http.Error(w, "Live video couldn't start. Try again.", http.StatusServiceUnavailable)
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.Error(w, "That camera isn't being watched.", http.StatusNotFound)
		return
	}
	if s.streams == nil {
		http.Error(w, "Live video isn't available.", http.StatusServiceUnavailable)
		return
	}
	ls, err := s.streams.Open(r.Context(), a.user.ID, a.session.ID, id)
	if err != nil {
		var refusal StreamRefusal
		if errors.As(err, &refusal) {
			http.Error(w, refusal.Message, refusal.Status)
		} else {
			http.Error(w, "The camera's video couldn't start. Try again.", http.StatusBadGateway)
		}
		return
	}
	defer ls.Close()
	// Logging out, or a session revoked, closes the session's streams. One
	// that happened while this stream was opening missed it, so the session
	// is checked again now that the stream is known.
	if _, err := s.session(r.Context(), c.Value); errors.Is(err, store.ErrNotFound) {
		http.Error(w, "Log in again to watch.", http.StatusUnauthorized)
		return
	}

	stop := make(chan struct{})
	defer close(stop)
	every := streamCheckEvery // read here, so a test can change it once the handler is done
	go func() {
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-stop:
				return
			case <-t.C:
				// Only a session that has ended closes the stream. Any other
				// failure, such as the stream's own end cancelling the
				// query, waits for the next check.
				if _, err := s.session(r.Context(), c.Value); errors.Is(err, store.ErrNotFound) {
					ls.Close()
					return
				}
			}
		}
	}()

	h := w.Header()
	h.Set("Content-Type", ls.Type)
	h.Set("Cache-Control", "no-store")
	rc := http.NewResponseController(w)
	// The player learns at once that the stream started, before go2rtc's
	// first bytes.
	w.WriteHeader(http.StatusOK)
	if rc.SetWriteDeadline(time.Now().Add(streamWriteWait)) != nil || rc.Flush() != nil {
		return
	}
	buf := make([]byte, 32<<10)
	for {
		n, err := ls.Body.Read(buf)
		if n > 0 {
			if rc.SetWriteDeadline(time.Now().Add(streamWriteWait)) != nil {
				return
			}
			if _, err := w.Write(buf[:n]); err != nil {
				return
			}
			if rc.Flush() != nil {
				return
			}
		}
		if err != nil {
			return
		}
	}
}

// closeStreams ends a session's streams, as it ends.
func (s *server) closeStreams(session int64) {
	if s.streams != nil {
		s.streams.CloseSession(session)
	}
}
