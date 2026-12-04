package store

import (
	"context"
	"testing"
)

func TestHealthSamples(t *testing.T) {
	st := openTest(t)
	ctx := context.Background()
	cam, _ := st.AddCamera(ctx, t0, Camera{Key: "cam1", Name: "n", Room: "r", Stream: "cam1", Status: "active"})
	cpu, temp, mem := 12.5, 51.0, int64(2100)
	fps := 5.0
	err := st.AddHealthSamples(ctx, []HealthSample{
		{At: t0, CPUPct: &cpu, TempC: &temp, MemAvailMB: &mem},
		{At: t0, CameraID: cam.ID, CameraFPS: &fps, Status: "online"},
		{At: t0, CameraID: cam.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	if n := count(t, st, "SELECT count(*) FROM health_sample WHERE camera_id IS NULL AND cpu_pct = 12.5 AND temp_c = 51 AND mem_avail_mb = 2100 AND disk_free_mb IS NULL"); n != 1 {
		t.Error("the host row is wrong")
	}
	if n := count(t, st, "SELECT count(*) FROM health_sample WHERE camera_id = ? AND camera_fps = 5 AND detect_fps IS NULL AND status = 'online'", cam.ID); n != 1 {
		t.Error("the camera row is wrong")
	}
	if n := count(t, st, "SELECT count(*) FROM health_sample WHERE camera_id = ? AND status IS NULL", cam.ID); n != 1 {
		t.Error("an unknown status wasn't stored as NULL")
	}
}
