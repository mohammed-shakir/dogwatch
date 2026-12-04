package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestCameraRegistry(t *testing.T) {
	st := openTest(t)
	ctx := context.Background()
	add := func(key string, sort int64) (Camera, error) {
		return st.AddCamera(ctx, t0, Camera{Key: key, Name: "Name " + key, Room: "Room " + key, Status: "planned", Stream: key, Sort: sort})
	}
	cam1, err := add("cam1", 0)
	if err != nil || cam1.ID == 0 || cam1.Sort != 1 || !cam1.CreatedAt.Equal(t0) {
		t.Fatalf("cam1: %+v, %v", cam1, err)
	}
	add("cam2", 0)
	add("cam3", 0)
	if _, err := add("cam1", 0); !errors.Is(err, ErrCameraExists) {
		t.Errorf("a second cam1: %v", err)
	}
	if _, err := st.AddCamera(ctx, t0, Camera{Key: "cam4", Name: "x", Room: "x", Stream: "x", Status: "broken"}); err == nil {
		t.Error("an unknown status was accepted")
	}
	list, err := st.Cameras(ctx)
	if err != nil || len(list) != 3 || list[0].Key != "cam1" || list[2].Key != "cam3" || list[2].Sort != 3 {
		t.Fatalf("Cameras: %+v, %v", list, err)
	}

	later := t0.Add(time.Hour)
	active, sort := "active", int64(0)
	c, err := st.UpdateCamera(ctx, later, "cam3", CameraChange{Status: &active, Sort: &sort})
	if err != nil || c.Status != "active" || !c.RetiredAt.IsZero() {
		t.Fatalf("activating cam3: %+v, %v", c, err)
	}
	if list, _ := st.Cameras(ctx); list[0].Key != "cam3" {
		t.Errorf("cam3 didn't move first: %+v", list)
	}
	retired := "retired"
	if c, _ := st.UpdateCamera(ctx, later, "cam2", CameraChange{Status: &retired}); !c.RetiredAt.Equal(later) {
		t.Errorf("retiring cam2: %+v", c)
	}
	if c, _ := st.UpdateCamera(ctx, later.Add(time.Hour), "cam2", CameraChange{Status: &retired}); !c.RetiredAt.Equal(later) {
		t.Errorf("retiring cam2 again moved its time: %+v", c)
	}
	if c, _ := st.UpdateCamera(ctx, later, "cam2", CameraChange{Status: &active}); !c.RetiredAt.IsZero() {
		t.Errorf("bringing cam2 back kept its retired time: %+v", c)
	}
	if _, err := st.UpdateCamera(ctx, later, "cam9", CameraChange{Status: &active}); !errors.Is(err, ErrNotFound) {
		t.Errorf("an unknown camera: %v", err)
	}
	broken := "broken"
	if _, err := st.UpdateCamera(ctx, later, "cam1", CameraChange{Status: &broken}); err == nil {
		t.Error("an unknown status was accepted")
	}
	if got, err := st.CameraByKey(ctx, "cam2"); err != nil || got.Status != "active" {
		t.Errorf("CameraByKey: %+v, %v", got, err)
	}

	// Every change is recorded against its camera; an unchanged one isn't.
	if n := count(t, st, "SELECT count(*) FROM system_event WHERE kind = 'camera_added' AND camera_id IS NOT NULL"); n != 3 {
		t.Errorf("%d camera_added events, want 3", n)
	}
	if n := count(t, st, "SELECT count(*) FROM system_event WHERE kind = 'camera_changed'"); n != 3 {
		t.Errorf("%d camera_changed events, want 3", n)
	}
	var detail string
	st.r.QueryRowContext(ctx, "SELECT detail FROM system_event WHERE kind = 'camera_changed' ORDER BY id LIMIT 1").Scan(&detail)
	if detail != "status=\"active\" sort=0" {
		t.Errorf("change detail %q", detail)
	}

	// Camera and zone names share one topic level.
	exec(t, st, "INSERT INTO zone (camera_id, frigate_name, type) VALUES (?, 'door1', 'door')", cam1.ID)
	if _, err := add("door1", 0); err == nil || !strings.Contains(err.Error(), "zone name") {
		t.Errorf("a camera named like a zone: %v", err)
	}
}
