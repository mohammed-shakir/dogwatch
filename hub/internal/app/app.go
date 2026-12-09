package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"time"

	"dogwatch/hub/internal/frigate"
	"dogwatch/hub/internal/ingest"
	"dogwatch/hub/internal/store"
	"dogwatch/hub/internal/web"
)

// Config is the hub's setup.
type Config struct {
	Push    Push
	Broker  ingest.Broker   // an empty URL turns recording Frigate's messages off
	Frigate *frigate.Client // nil: Frigate's config isn't read
	Go2rtc  *frigate.Live   // nil: nothing plays live
	Site    Site
}

// Serve runs the hub on ln until ctx is cancelled, then shuts down gracefully.
func Serve(ctx context.Context, ln net.Listener, st *store.Store, c Config) error {
	var md *media // snapshots and clips come from Frigate
	if c.Frigate != nil {
		var err error
		if md, err = newMedia(st, c.Frigate); err != nil {
			return err
		}
	}
	if err := st.FailQueuedDeliveries(ctx); err != nil {
		slog.Error("recording a push failed", "err", err)
	}
	var background sync.WaitGroup
	jobsCtx, stopJobs := context.WithCancel(ctx)
	background.Go(func() { (&jobs{st: st, now: time.Now}).run(jobsCtx) })
	cfg := web.Config{Store: st}
	if p := c.Push; p.Sender != nil {
		addresses := newAddressFile(st, p.Dir)
		background.Go(func() { addresses.run(jobsCtx) })
		cfg.Push, cfg.PushChanged = p.Sender, addresses.changed
	}
	watch := newFrigateWatch(st, c.Frigate)
	notes := newNotices(st, c.Push.Sender)
	background.Go(func() { notes.run(jobsCtx) })
	act := newActivity(st)
	act.outages.notify = notes.send
	act.alerts = newBarkAlerts(st, c.Push.Sender)
	background.Go(func() { act.alerts.run(jobsCtx) })
	if md != nil {
		md.base = jobsCtx
		act.snap, cfg.Media = md.snapshot, md
		background.Go(func() { md.run(jobsCtx) })
	}
	background.Go(func() { act.run(jobsCtx) })
	if c.Broker.URL != "" {
		watch.in = ingest.New(ingest.Options{Store: st, Broker: c.Broker, OnFrigateOnline: watch.changed, Inputs: act.inputs})
		background.Go(func() { watch.in.Run(jobsCtx) })
	}
	// Monitoring switches only with both ways to Frigate, and the cameras play
	// live only while it is on.
	var streams *viewers
	if watch.in != nil && c.Frigate != nil {
		sw := newMonitoring(st, frigateLink{watch.in, c.Frigate}, act, notes.send, act.feed)
		if c.Go2rtc != nil {
			streams = newViewers(c.Go2rtc)
			sw.viewers, cfg.Streams = streams, streams
		}
		background.Go(func() { sw.run(jobsCtx) })
		cfg.Toggle = sw.Request
	}
	background.Go(func() { watch.run(jobsCtx) })
	var state func() ingest.State
	if watch.in != nil {
		state = watch.in.State
	}
	mon := newMonitor(st, state, watch, c.Site)
	mon.rec.notify = notes.send
	background.Go(func() { mon.run(jobsCtx) })
	cfg.Health, cfg.Live = mon.report, act.feed
	defer func() {
		stopJobs()
		background.Wait()
	}()

	srv := &http.Server{
		Handler:           web.New(cfg),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
	}
	// Live updates and video stream until the hub shuts down.
	srv.RegisterOnShutdown(act.feed.close)
	srv.RegisterOnShutdown(streams.shutdown)
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	slog.Info("hub started", "addr", ln.Addr().String())

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := srv.Shutdown(shutdownCtx)
	if serveErr := <-errc; !errors.Is(serveErr, http.ErrServerClosed) {
		err = errors.Join(err, serveErr)
	}
	slog.Info("hub stopped")
	return err
}

// CheckHealth asks a running hub for /healthz; Docker's health check runs it.
func CheckHealth(ctx context.Context, url string) error {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("health check: %s", res.Status)
	}
	return nil
}
