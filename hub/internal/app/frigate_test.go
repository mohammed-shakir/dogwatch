package app

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"dogwatch/hub/internal/frigate"
	"dogwatch/hub/internal/store"
)

// fakeFrigate serves /api/config, or fails while down is set.
func fakeFrigate(t *testing.T, config string) (*frigate.Client, *atomic.Bool) {
	var down atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down.Load() || r.URL.Path != "/api/config" {
			http.Error(w, "no", http.StatusBadGateway)
			return
		}
		w.Write([]byte(config))
	}))
	t.Cleanup(srv.Close)
	return frigate.NewClient(srv.URL+"/", nil), &down
}

const twoCameras = `{"profiles":{"off":{"friendly_name":"Off"}},"cameras":{
	"cam1":{"audio":{"enabled":true,"listen":["bark"]},"mqtt":{"enabled":false},"zones":{"door1":{"coordinates":"0,0"}},"profiles":{"off":{"enabled":false}}},
	"cam2":{"audio":{"enabled":true,"listen":["bark"]},"mqtt":{"enabled":false},"zones":{},"profiles":{"off":{"enabled":false}}}}}`

func TestFrigateWatch(t *testing.T) {
	st := openStore(t)
	ctx := context.Background()
	st.AddCamera(ctx, t0, store.Camera{Key: "cam3", Name: "n", Room: "r", Stream: "cam3", Status: "planned"})
	fr, down := fakeFrigate(t, twoCameras)
	w := newFrigateWatch(st, fr)
	w.refresh(ctx)
	if w.cfg == nil || len(w.cfg.Cameras) != 2 || w.cfgErr != nil || len(w.cameras) != 1 {
		t.Fatalf("after a refresh: %+v %v %+v", w.cfg, w.cfgErr, w.cameras)
	}
	if off := w.cfg.Cameras["cam1"].Profiles["off"].Enabled; off == nil || *off {
		t.Errorf("cam1's off profile: %v", off)
	}

	// The sorter knows the registry's cameras and Frigate's cameras and zones.
	s := sorterFor(w.cameras, w.cfg)
	for topic, camera := range map[string]string{
		"frigate/cam1/dog": "cam1", "frigate/cam2/dog": "cam2", "frigate/cam3/dog": "cam3", "frigate/door1/dog": "cam1", "frigate/cam4/dog": "",
	} {
		if got := s.Sort(topic, nil).Camera; got != camera {
			t.Errorf("%s: camera %q, want %q", topic, got, camera)
		}
	}

	// While Frigate is down, the last config stays, with the error.
	down.Store(true)
	w.refresh(ctx)
	if w.cfg == nil || w.cfgErr == nil {
		t.Errorf("Frigate down: %+v %v", w.cfg, w.cfgErr)
	}
}
