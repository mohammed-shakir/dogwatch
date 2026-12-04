package app

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"dogwatch/hub/internal/frigate"
	"dogwatch/hub/internal/ingest"
	"dogwatch/hub/internal/store"
)

// frigateWatch reads the camera registry and Frigate's config every minute,
// and as soon as Frigate comes online, so the topic sorter knows every camera
// and zone name.
type frigateWatch struct {
	st   *store.Store
	fr   *frigate.Client // nil: Frigate's config isn't read
	in   *ingest.Ingest
	kick chan struct{}

	mu        sync.Mutex
	cameras   []store.Camera
	cfg       *frigate.Config // the last config read
	cfgAt     time.Time
	cfgErr    error // why the last read failed; nil after a good one
	regFailed bool
}

func newFrigateWatch(st *store.Store, fr *frigate.Client) *frigateWatch {
	return &frigateWatch{st: st, fr: fr, kick: make(chan struct{}, 1)}
}

// changed asks for a fresh read without waiting for it.
func (w *frigateWatch) changed() {
	select {
	case w.kick <- struct{}{}:
	default:
	}
}

func (w *frigateWatch) run(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		w.refresh(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-w.kick:
		}
	}
}

func (w *frigateWatch) refresh(ctx context.Context) {
	cams, err := w.st.Cameras(ctx)
	w.mu.Lock()
	switch {
	case err != nil && !w.regFailed:
		slog.Error("reading the camera registry failed", "err", err)
	case err == nil && w.regFailed:
		slog.Info("reading the camera registry works again")
	}
	w.regFailed = err != nil
	if err == nil {
		w.cameras = cams
	}
	w.mu.Unlock()

	if w.fr != nil {
		cfg, err := w.fr.Config(ctx)
		w.mu.Lock()
		w.cfgErr = err
		if err == nil {
			w.cfg, w.cfgAt = cfg, time.Now()
		}
		w.mu.Unlock()
	}
	if w.in != nil {
		w.mu.Lock()
		s := sorterFor(w.cameras, w.cfg)
		w.mu.Unlock()
		w.in.SetSorter(s)
	}
}

// registry is the camera registry as last read.
func (w *frigateWatch) registry() []store.Camera {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.cameras
}

// snapshot is the registry and Frigate's config as last read, and why the
// latest read of the config failed.
func (w *frigateWatch) snapshot() ([]store.Camera, *frigate.Config, time.Time, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.cameras, w.cfg, w.cfgAt, w.cfgErr
}

// sorterFor knows the registry's cameras, and the cameras and zones in
// Frigate's last config, which the sorter needs because zone topics look like
// camera topics.
func sorterFor(cams []store.Camera, cfg *frigate.Config) *frigate.Sorter {
	var names []string
	zones := map[string]string{}
	for _, c := range cams {
		names = append(names, c.Key)
	}
	if cfg != nil {
		for name, c := range cfg.Cameras {
			names = append(names, name)
			for z := range c.Zones {
				zones[z] = name
			}
		}
	}
	return frigate.NewSorter(names, zones)
}
