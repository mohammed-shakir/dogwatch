package app

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"dogwatch/hub/internal/frigate"
	"dogwatch/hub/internal/store"
	"dogwatch/hub/internal/web"
)

// fakeSource is go2rtc: each stream plays until its context ends.
type fakeSource struct {
	mu      sync.Mutex
	streams []fakeStream
	fail    error
}

type fakeStream struct {
	name string
	ctx  context.Context
}

func (f *fakeSource) Stream(ctx context.Context, name string) (string, io.ReadCloser, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return "", nil, f.fail
	}
	f.streams = append(f.streams, fakeStream{name, ctx})
	pr, pw := io.Pipe()
	go func() {
		<-ctx.Done()
		pw.CloseWithError(ctx.Err())
	}()
	return `video/mp4; codecs="avc1.640029,mp4a.40.2"`, pr, nil
}

// playing names the streams go2rtc is still sending.
func (f *fakeSource) playing() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, s := range f.streams {
		if s.ctx.Err() == nil {
			out = append(out, s.name)
		}
	}
	return out
}

var twoCams = []store.Camera{{ID: 1, Stream: "cam1"}, {ID: 2, Stream: "cam2"}}

func refusedWith(t *testing.T, what string, err error, status int) {
	t.Helper()
	var r web.StreamRefusal
	if !errors.As(err, &r) || r.Status != status {
		t.Errorf("%s: %v, want a %d refusal", what, err, status)
	}
}

func mustOpen(t *testing.T, v *viewers, user, session, camera int64) *web.LiveStream {
	t.Helper()
	ls, err := v.Open(context.Background(), user, session, camera)
	if err != nil {
		t.Fatalf("open camera %d for session %d: %v", camera, session, err)
	}
	return ls
}

func TestViewersRefuse(t *testing.T) {
	src := &fakeSource{}
	v := newViewers(src)
	_, err := v.Open(context.Background(), 1, 1, 1)
	refusedWith(t, "monitoring not on", err, http.StatusConflict)

	v.allow(twoCams)
	_, err = v.Open(context.Background(), 1, 1, 3)
	refusedWith(t, "a camera not in the session", err, http.StatusNotFound)
	mustOpen(t, v, 1, 1, 1)

	v.beginOff()
	if got := src.playing(); len(got) != 0 {
		t.Errorf("asking for off left %v playing", got)
	}
	_, err = v.Open(context.Background(), 1, 1, 1)
	refusedWith(t, "off asked for", err, http.StatusConflict)
	v.endOff()
	mustOpen(t, v, 1, 1, 1)

	src.fail = frigate.ErrNoStream
	if _, err := v.Open(context.Background(), 2, 2, 2); !errors.Is(err, frigate.ErrNoStream) {
		t.Errorf("go2rtc's failure: %v", err)
	}
	src.fail = nil

	v.shutdown()
	if got := src.playing(); len(got) != 0 {
		t.Errorf("shutting down left %v playing", got)
	}
	v.allow(twoCams)
	_, err = v.Open(context.Background(), 1, 1, 1)
	refusedWith(t, "after shutdown", err, http.StatusServiceUnavailable)
	if len(v.open) != 0 {
		t.Errorf("%d streams registered", len(v.open))
	}
}

// A session plays one stream; four play at most.
func TestViewersLimits(t *testing.T) {
	src := &fakeSource{}
	v := newViewers(src)
	v.allow(twoCams)
	first := mustOpen(t, v, 1, 1, 1)
	mustOpen(t, v, 1, 1, 2)
	if got := src.playing(); len(got) != 1 || got[0] != "cam2" {
		t.Errorf("playing %v, want the second camera alone", got)
	}
	if _, err := first.Body.Read(make([]byte, 1)); err == nil {
		t.Error("the replaced stream still reads")
	}
	for s := int64(2); s <= 4; s++ {
		mustOpen(t, v, s, s, 1)
	}
	_, err := v.Open(context.Background(), 5, 5, 1)
	refusedWith(t, "a fifth", err, http.StatusTooManyRequests)
	// Its own replacement still works when full.
	mustOpen(t, v, 4, 4, 2)
}

// Streams close with their session, their person's other sessions, their
// camera leaving the session, and monitoring leaving "on".
func TestViewersClose(t *testing.T) {
	src := &fakeSource{}
	v := newViewers(src)
	v.allow(twoCams)
	a1 := mustOpen(t, v, 1, 11, 1)
	mustOpen(t, v, 1, 12, 1)
	mustOpen(t, v, 1, 13, 2)
	mustOpen(t, v, 2, 21, 2)

	v.CloseSession(11)
	if len(src.playing()) != 3 {
		t.Errorf("after closing a session: %v", src.playing())
	}
	v.CloseUser(1, 12)
	if got := src.playing(); len(got) != 2 {
		t.Errorf("after closing a person's other sessions: %v", got)
	}
	v.allow(twoCams[:1])
	if got := src.playing(); len(got) != 1 || got[0] != "cam1" {
		t.Errorf("after a camera left: %v", got)
	}
	v.allow(nil)
	if got := src.playing(); len(got) != 0 {
		t.Errorf("after monitoring left on: %v", got)
	}
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(a1.Close)
	}
	wg.Wait()
	if len(v.open) != 0 {
		t.Errorf("%d streams registered", len(v.open))
	}
}

// Closing a stream ends go2rtc's side of it, which is what lets the camera go.
func TestViewersEndGo2rtcRequest(t *testing.T) {
	ended := make(chan struct{}, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", `video/mp4; codecs="avc1.640029"`)
		w.Write([]byte("init"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		ended <- struct{}{}
	}))
	defer srv.Close()
	v := newViewers(frigate.NewLive(srv.URL))
	v.allow(twoCams)
	for i, end := range []func(){func() { v.CloseSession(1) }, v.beginOff} {
		ls := mustOpen(t, v, 1, 1, 1)
		if _, err := io.ReadFull(ls.Body, make([]byte, 4)); err != nil {
			t.Fatal(err)
		}
		end()
		select {
		case <-ended:
		case <-time.After(5 * time.Second):
			t.Fatalf("%d: go2rtc's request didn't end", i)
		}
		ls.Close()
	}
}
