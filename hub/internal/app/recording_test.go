package app

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"dogwatch/hub/internal/frigate"
	"dogwatch/hub/internal/ingest"
	"dogwatch/hub/internal/push"
	"dogwatch/hub/internal/store"
)

const (
	noContinuous = `{"cameras":{
		"cam1":{"record":{"enabled":true,"continuous":{"days":0}}},
		"ground_truth":{"record":{"enabled":false,"continuous":{"days":3}}}}}`
	continuous = `{"cameras":{
		"cam1":{"record":{"enabled":true,"continuous":{"days":0}}},
		"ground_truth":{"record":{"enabled":true,"continuous":{"days":3}}}}}`
)

func parseConfig(t *testing.T, s string) *frigate.Config {
	t.Helper()
	var cfg frigate.Config
	if err := json.Unmarshal([]byte(s), &cfg); err != nil {
		t.Fatal(err)
	}
	return &cfg
}

type reminders struct {
	t    *testing.T
	dir  string
	st   *store.Store
	sent []push.Message
}

func newReminders(t *testing.T) *reminders {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return &reminders{t: t, dir: dir, st: st}
}

// watch is a continuous watch on the store, as after a hub start.
func (r *reminders) watch() *continuousWatch {
	return &continuousWatch{st: r.st, notify: func(m push.Message) { r.sent = append(r.sent, m) }}
}

func (r *reminders) events() []string {
	r.t.Helper()
	return queryDir(r.t, r.dir, "SELECT kind || ' ' || detail FROM system_event WHERE kind LIKE 'continuous%' ORDER BY id")
}

func TestContinuousRecordingReminders(t *testing.T) {
	ctx := context.Background()
	r := newReminders(t)
	c := r.watch()
	on, off := parseConfig(t, continuous), parseConfig(t, noContinuous)
	at := func(d time.Duration) time.Time { return t0.Add(d) }

	c.check(ctx, at(0), nil)
	c.check(ctx, at(0), off)
	if got := r.events(); len(got) != 0 || c.warning(at(0)) != "" {
		t.Fatalf("without continuous recording: %q, %q", got, c.warning(at(0)))
	}

	start := time.Minute
	c.check(ctx, at(start), on)
	if w := c.warning(at(start)); !strings.Contains(w, "(ground_truth)") || !strings.Contains(w, "since "+clock(at(start), at(start))) {
		t.Errorf("warning: %q", w)
	}
	for _, d := range []time.Duration{2 * time.Minute, 72*time.Hour - time.Second} {
		c.check(ctx, at(start+d), on)
	}
	if len(r.sent) != 0 {
		t.Fatalf("reminded before 72 hours: %+v", r.sent)
	}
	c.check(ctx, at(start+72*time.Hour), on)
	if len(r.sent) != 1 {
		t.Fatalf("at 72 hours: %d reminders", len(r.sent))
	}
	if m := r.sent[0]; !strings.Contains(m.Body, "(ground_truth)") || m.URL != "/health" || m.Topic != "recording" {
		t.Errorf("reminder: %+v", m)
	}
	c.check(ctx, at(start+96*time.Hour-time.Second), on)
	if len(r.sent) != 1 {
		t.Fatalf("a second reminder within the day: %d", len(r.sent))
	}
	c.check(ctx, at(start+96*time.Hour), on)
	if len(r.sent) != 2 {
		t.Fatalf("a day later: %d reminders", len(r.sent))
	}

	// A restarted hub keeps the first sighting and the last reminder.
	c = r.watch()
	c.check(ctx, at(start+97*time.Hour), on)
	if len(r.sent) != 2 {
		t.Errorf("after a restart, within the day: %d reminders", len(r.sent))
	}
	if w := c.warning(at(start + 97*time.Hour)); !strings.Contains(w, "since "+clock(at(start), at(start+97*time.Hour))) {
		t.Errorf("after a restart: %q", w)
	}
	c.check(ctx, at(start+120*time.Hour), on)
	if len(r.sent) != 3 {
		t.Errorf("after a restart, a day later: %d reminders", len(r.sent))
	}

	// Off ends the warning and the reminders.
	c.check(ctx, at(start+121*time.Hour), off)
	c.check(ctx, at(start+200*time.Hour), off)
	if len(r.sent) != 3 || c.warning(at(start+200*time.Hour)) != "" {
		t.Errorf("after off: %d reminders, %q", len(r.sent), c.warning(at(start+200*time.Hour)))
	}

	// On again counts from the new sighting.
	again := start + 201*time.Hour
	c.check(ctx, at(again), on)
	c.check(ctx, at(again+72*time.Hour-time.Second), on)
	if len(r.sent) != 3 {
		t.Errorf("on again, before 72 hours: %d reminders", len(r.sent))
	}
	c.check(ctx, at(again+72*time.Hour), on)
	if len(r.sent) != 4 {
		t.Errorf("on again, at 72 hours: %d reminders", len(r.sent))
	}

	want := []string{
		"continuous_recording_on ground_truth",
		"continuous_recording_reminder ground_truth",
		"continuous_recording_reminder ground_truth",
		"continuous_recording_reminder ground_truth",
		"continuous_recording_off ",
		"continuous_recording_on ground_truth",
		"continuous_recording_reminder ground_truth",
	}
	if got := r.events(); !slices.Equal(got, want) {
		t.Errorf("events:\n%q\nwant\n%q", got, want)
	}
}

func TestContinuousRecordingSetting(t *testing.T) {
	ctx := context.Background()
	r := newReminders(t)
	if err := r.st.SetSetting(ctx, t0, "continuous_notice_after_h", 1, 0); err != nil {
		t.Fatal(err)
	}
	c := r.watch()
	on := parseConfig(t, continuous)
	c.check(ctx, t0, on)
	c.check(ctx, t0.Add(time.Hour-time.Second), on)
	if len(r.sent) != 0 {
		t.Fatalf("before an hour: %d reminders", len(r.sent))
	}
	c.check(ctx, t0.Add(time.Hour), on)
	if len(r.sent) != 1 {
		t.Errorf("at an hour: %d reminders", len(r.sent))
	}
}

// The health page warns while a camera records continuously.
func TestHealthContinuousRecording(t *testing.T) {
	fr, _ := fakeFrigate(t, `{"profiles":{"off":{"friendly_name":"Off"}},"cameras":{
		"cam1":{"profiles":{"off":{"enabled":false}}},
		"cam3":{"profiles":{"off":{"enabled":false}}},
		"ground_truth":{"record":{"enabled":true,"continuous":{"days":3}},"profiles":{"off":{"enabled":false}}}}}`)
	h := newMonitorHarness(t, fr)
	ctx := context.Background()
	h.state = ingest.State{Broker: true, Frigate: "online"}
	h.run0(ctx)
	h.tick(ctx)
	want := "Continuous recording is on (ground_truth), since " + clock(t0, t0) + ". Turn it off after the activity check's test window."
	if got := h.report(ctx).Warnings; !slices.Contains(got, want) {
		t.Errorf("warnings: %q", got)
	}
}
