package store

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestMonitoringSessions(t *testing.T) {
	st := openTest(t)
	ctx := context.Background()
	s := func(sec int) time.Time { return t0.Add(time.Duration(sec) * time.Second) }
	user, err := st.CreateUser(ctx, t0, "alice", "Alice", "x")
	if err != nil {
		t.Fatal(err)
	}
	var cams []int64
	for _, key := range []string{"cam1", "cam2"} {
		c, err := st.AddCamera(ctx, t0, Camera{Key: key, Name: key, Room: key, Stream: key, Status: "active"})
		if err != nil {
			t.Fatal(err)
		}
		cams = append(cams, c.ID)
	}
	if _, ok, err := st.LatestMonitoring(ctx); ok || err != nil {
		t.Fatalf("a session before any: %v, %v", ok, err)
	}

	// Turned on by alice, with one camera reporting in; then turned off.
	id, err := st.RequestMonitoring(ctx, s(0), user, cams)
	if err != nil {
		t.Fatal(err)
	}
	if m, _, _ := st.LatestMonitoring(ctx); !m.Open() || !m.ResumesOn() || m.StartedBy != user || !m.StartedAt.IsZero() {
		t.Errorf("requested: %+v", m)
	}
	if err := st.ConfirmMonitoring(ctx, id, s(5), cams[:1]); err != nil {
		t.Fatal(err)
	}
	if got := st.rowsAsText(t, "SELECT camera_id || ' ' || ifnull(confirmed_at, '-') FROM session_camera ORDER BY camera_id"); strings.Join(got, ",") != "1 "+ms(s(5))+",2 -" {
		t.Errorf("session cameras %v", got)
	}
	if err := st.RequestMonitoringEnd(ctx, id, s(60), user); err != nil {
		t.Fatal(err)
	}
	if m, _, _ := st.LatestMonitoring(ctx); !m.Open() || m.ResumesOn() || m.EndRequestedBy != user || !m.EndRequestedAt.Equal(s(60)) {
		t.Errorf("end requested: %+v", m)
	}
	if err := st.EndMonitoring(ctx, id, s(62), "user"); err != nil {
		t.Fatal(err)
	}
	m, _, _ := st.LatestMonitoring(ctx)
	if m.Open() || m.ResumesOn() || !m.StartedAt.Equal(s(5)) || !m.EndedAt.Equal(s(62)) || m.EndReason != "user" {
		t.Errorf("ended: %+v", m)
	}

	// The hub turns it back on after a restart, then stops without ending it:
	// the next hub ends it at the last health sample.
	id, err = st.RequestMonitoring(ctx, s(100), 0, cams)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.ConfirmMonitoring(ctx, id, s(110), cams); err != nil {
		t.Fatal(err)
	}
	if err := st.AddHealthSamples(ctx, []HealthSample{{At: s(150)}, {At: s(170), CameraID: cams[0]}}); err != nil {
		t.Fatal(err)
	}
	if err := st.EndMonitoring(ctx, id, time.Time{}, "hub_down"); err != nil {
		t.Fatal(err)
	}
	m, _, _ = st.LatestMonitoring(ctx)
	if m.StartedBy != 0 || !m.EndedAt.Equal(s(150)) || !m.ResumesOn() {
		t.Errorf("after a hub that stopped: %+v", m)
	}
	// Ending twice changes nothing.
	if err := st.EndMonitoring(ctx, id, s(999), "user"); err != nil {
		t.Fatal(err)
	}
	if m2, _, _ := st.LatestMonitoring(ctx); m2 != m {
		t.Errorf("ended twice: %+v", m2)
	}
	// A request that never confirmed ends at its request, not before.
	id, err = st.RequestMonitoring(ctx, s(200), 0, cams)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.EndMonitoring(ctx, id, time.Time{}, "hub_down"); err != nil {
		t.Fatal(err)
	}
	if m, _, _ = st.LatestMonitoring(ctx); !m.EndedAt.Equal(s(200)) {
		t.Errorf("unconfirmed, then the hub stopped: %+v", m)
	}

	want := []string{
		"1 monitoring_on_requested session 1, cameras 2", "- monitoring_on session 1, cameras 1",
		"1 monitoring_off_requested session 1", "- monitoring_ended session 1, user",
		"- monitoring_on_requested session 2, cameras 2", "- monitoring_on session 2, cameras 2",
		"- monitoring_ended session 2, hub_down",
		"- monitoring_on_requested session 3, cameras 2", "- monitoring_ended session 3, hub_down",
	}
	got := st.rowsAsText(t, "SELECT ifnull(user_id, '-') || ' ' || kind || ' ' || detail FROM system_event WHERE kind LIKE 'monitoring%' ORDER BY id")
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("events:\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestResumesOn(t *testing.T) {
	at := t0
	for _, c := range []struct {
		m    Monitoring
		want bool
	}{
		{Monitoring{}, true},
		{Monitoring{StartedAt: at}, true},
		{Monitoring{EndRequestedAt: at}, false},
		{Monitoring{EndedAt: at, EndReason: "user"}, false},
		{Monitoring{EndedAt: at, EndReason: "failure"}, false},
		{Monitoring{EndedAt: at, EndReason: "restart"}, true},
		{Monitoring{EndedAt: at, EndReason: "hub_down"}, true},
	} {
		if got := c.m.ResumesOn(); got != c.want {
			t.Errorf("%+v resumes on: %v, want %v", c.m, got, c.want)
		}
	}
}
