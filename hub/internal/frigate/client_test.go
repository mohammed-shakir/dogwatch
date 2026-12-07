package frigate

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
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
