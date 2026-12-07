package frigate

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A stream is asked for by name alone, and its codecs come back with it.
func TestLiveStream(t *testing.T) {
	gone := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/stream.mp4" || r.URL.RawQuery != "src=cam_1" || r.UserAgent() != "dogwatch-hub" {
			t.Errorf("request %s %q %q", r.URL.Path, r.URL.RawQuery, r.UserAgent())
		}
		w.Header().Set("Content-Type", `video/mp4; codecs="avc1.640029,mp4a.40.2"`)
		w.Write([]byte("init"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		close(gone)
	}))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	ct, body, err := NewLive(srv.URL+"/").Stream(ctx, "cam_1")
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	if ct != `video/mp4; codecs="avc1.640029,mp4a.40.2"` {
		t.Errorf("content type %q", ct)
	}
	b := make([]byte, 4)
	if _, err := io.ReadFull(body, b); err != nil || string(b) != "init" {
		t.Errorf("read %q, %v", b, err)
	}
	// Cancelling ends go2rtc's side too, which is what frees the camera.
	cancel()
	select {
	case <-gone:
	case <-time.After(5 * time.Second):
		t.Error("go2rtc's request didn't end")
	}
}

// Anything but a stream is refused, and go2rtc's words never come back.
func TestLiveStreamRefused(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("src") {
		case "missing":
			http.Error(w, "stream not found: rtsp://user:secret@192.0.2.9/stream1", http.StatusNotFound)
		case "text":
			w.Header().Set("Content-Type", "text/plain")
			w.Write([]byte("rtsp://user:secret@192.0.2.9/stream1"))
		case "moved":
			http.Redirect(w, r, "/api/stream.m3u8?src=moved", http.StatusMovedPermanently)
		}
	}))
	defer srv.Close()
	l := NewLive(srv.URL)
	for _, name := range []string{"missing", "text", "moved"} {
		_, body, err := l.Stream(context.Background(), name)
		if !errors.Is(err, ErrNoStream) || body != nil {
			t.Errorf("%s: %v", name, err)
		}
		if err != nil && strings.Contains(err.Error(), "secret") {
			t.Errorf("%s: go2rtc's answer came back: %v", name, err)
		}
	}
	for _, name := range []string{"rtsp://192.0.2.9/stream1", "exec:sh", ""} {
		if _, _, err := l.Stream(context.Background(), name); err == nil || errors.Is(err, ErrNoStream) {
			t.Errorf("%q reached go2rtc: %v", name, err)
		}
	}
}
