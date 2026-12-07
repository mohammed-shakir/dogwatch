package frigate

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"
)

// An idle source is listed with its url alone; Frigate adds the url, without
// credentials, to a connected one too.
func TestConnectedStreams(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/go2rtc/streams" {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(`{
			"idle": {"producers": [{"url": "rtsp://192.0.2.10:554/stream1"}], "consumers": null},
			"left": {"producers": [{"url": "ffmpeg:virtual?video#video=h264"}], "consumers": []},
			"none": {"producers": null, "consumers": null},
			"watched": {"producers": [{"id": 3, "format_name": "rtsp", "protocol": "rtsp+tcp", "url": "rtsp://192.0.2.11:554/stream1"}],
				"consumers": [{"id": 4, "format_name": "mse/fmp4"}]},
			"second": {"producers": [{"url": "a"}, {"id": 5, "url": "b"}]}
		}`))
	}))
	defer srv.Close()
	got, err := NewClient(srv.URL, nil).ConnectedStreams(context.Background())
	if err != nil || !slices.Equal(got, []string{"second", "watched"}) {
		t.Errorf("connected %q, %v", got, err)
	}
}

func TestMedia(t *testing.T) {
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.RequestURI())
		switch r.URL.Path {
		case "/api/cam1/latest.jpg":
			w.Write([]byte("jpeg"))
		case "/api/cam1/recordings":
			w.Write([]byte(`[{"start_time": 100.0, "end_time": 110.0}, {"start_time": 110.0, "end_time": 120.25}]`))
		case "/api/cam2/recordings":
			w.Write([]byte(`[]`))
		case "/api/cam1/start/95/end/125/clip.mp4":
			w.Write([]byte("0123456789"))
		default:
			http.Error(w, "No recordings found", http.StatusBadRequest)
		}
	}))
	defer srv.Close()
	c := NewClient(srv.URL, nil)
	ctx := context.Background()

	if b, err := c.Latest(ctx, "cam1", 4); err != nil || string(b) != "jpeg" {
		t.Errorf("Latest: %q %v", b, err)
	}
	if _, err := c.Latest(ctx, "cam1", 3); !errors.Is(err, ErrTooLarge) {
		t.Errorf("Latest over the size: %v", err)
	}
	until, err := c.RecordedUntil(ctx, "cam1", time.Unix(95, 0), time.UnixMilli(125500))
	if err != nil || !until.Equal(time.UnixMilli(120250)) {
		t.Errorf("RecordedUntil: %v %v", until, err)
	}
	if until, err := c.RecordedUntil(ctx, "cam2", time.Unix(95, 0), time.Unix(125, 0)); err != nil || !until.IsZero() {
		t.Errorf("RecordedUntil, none: %v %v", until, err)
	}
	var b bytes.Buffer
	if err := c.Clip(ctx, "cam1", 95, 125, &b, 10); err != nil || b.String() != "0123456789" {
		t.Errorf("Clip: %q %v", b.String(), err)
	}
	if err := c.Clip(ctx, "cam1", 95, 125, io.Discard, 9); !errors.Is(err, ErrTooLarge) {
		t.Errorf("Clip over the size: %v", err)
	}
	var se *StatusError
	if err := c.Clip(ctx, "cam1", 1, 2, io.Discard, 10); !errors.As(err, &se) || se.Status != 400 {
		t.Errorf("Clip without recordings: %v", err)
	}
	// A name is one path segment, whatever it holds.
	c.Latest(ctx, "../config", 4)
	want := []string{"/api/cam1/latest.jpg", "/api/cam1/latest.jpg", "/api/cam1/recordings?after=95.000&before=125.500",
		"/api/cam2/recordings?after=95.000&before=125.000", "/api/cam1/start/95/end/125/clip.mp4",
		"/api/cam1/start/95/end/125/clip.mp4", "/api/cam1/start/1/end/2/clip.mp4", "/api/..%2Fconfig/latest.jpg"}
	if !slices.Equal(paths, want) {
		t.Errorf("paths\n%q\nwant\n%q", paths, want)
	}
}
