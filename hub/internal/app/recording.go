package app

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"dogwatch/hub/internal/frigate"
	"dogwatch/hub/internal/push"
	"dogwatch/hub/internal/store"
)

// Continuous recording is allowed only as the activity check's ground truth,
// for its test window. The first sighting and the reminders are system
// events, so a restarted hub keeps counting from them.
const (
	recordingOn       = "continuous_recording_on"
	recordingOff      = "continuous_recording_off"
	recordingReminder = "continuous_recording_reminder"
	remindEvery       = 24 * time.Hour
)

// continuousWatch notices cameras that record continuously in Frigate's
// config. Once one has for continuous_notice_after_h, both phones are
// reminded once a day until none does.
type continuousWatch struct {
	st     *store.Store
	notify func(push.Message) // nil: reminders go nowhere

	mu       sync.Mutex
	loaded   bool
	since    time.Time // zero while no camera records continuously
	remindAt time.Time
	cameras  []string
}

// check compares Frigate's last config with what was seen before. Without a
// config it changes nothing.
func (c *continuousWatch) check(ctx context.Context, now time.Time, cfg *frigate.Config) {
	if cfg == nil || !c.load(ctx) {
		return
	}
	var names []string
	for _, name := range frigateCameras(cfg) {
		if cfg.Cameras[name].RecordsContinuously() {
			names = append(names, name)
		}
	}
	list := strings.Join(names, ", ")
	set, err := c.st.Settings(ctx)
	if err != nil {
		slog.Error("reading settings failed", "err", err)
		return
	}
	after := time.Duration(set.Get("continuous_notice_after_h")) * time.Hour

	c.mu.Lock()
	var kind string
	switch {
	case len(names) > 0 && c.since.IsZero():
		c.since, kind = now, recordingOn
	case len(names) == 0 && !c.since.IsZero():
		c.since, kind = time.Time{}, recordingOff
	}
	c.cameras = names
	since := c.since
	remind := !since.IsZero() && now.Sub(since) >= after && (c.remindAt.Before(since) || now.Sub(c.remindAt) >= remindEvery)
	if remind {
		c.remindAt = now
	}
	c.mu.Unlock()

	if kind != "" {
		c.event(ctx, now, kind, list)
	}
	if remind {
		c.event(ctx, now, recordingReminder, list)
		if c.notify != nil {
			c.notify(push.Message{Title: "dogwatch", URL: "/health", Topic: "recording",
				Body: fmt.Sprintf("Continuous recording is still on (%s), since %s. The test window is over: turn it off.", list, clock(since, now))})
		}
	}
}

// load reads the last sighting and reminder once.
func (c *continuousWatch) load(ctx context.Context) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.loaded {
		return true
	}
	at, kind, ok, err := c.st.LastSystemEvent(ctx, recordingOn, recordingOff)
	if err != nil {
		slog.Error("reading continuous recording's events failed", "err", err)
		return false
	}
	if ok && kind == recordingOn {
		c.since = at
	}
	at, _, ok, err = c.st.LastSystemEvent(ctx, recordingReminder)
	if err != nil {
		slog.Error("reading continuous recording's events failed", "err", err)
		return false
	}
	if ok {
		c.remindAt = at
	}
	c.loaded = true
	return true
}

func (c *continuousWatch) event(ctx context.Context, at time.Time, kind, detail string) {
	if err := c.st.AddSystemEvent(ctx, at, kind, detail); err != nil {
		slog.Error("recording a system event failed", "err", err)
	}
}

// warning is the health page's line while a camera records continuously.
func (c *continuousWatch) warning(now time.Time) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.since.IsZero() {
		return ""
	}
	return fmt.Sprintf("Continuous recording is on (%s), since %s. Turn it off after the activity check's test window.",
		strings.Join(c.cameras, ", "), clock(c.since, now))
}
