package frigate

import "testing"

func TestSort(t *testing.T) {
	s := NewSorter([]string{"cam1", "cam2"}, map[string]string{"door1": "cam1", "bowls2": "cam2"})
	event := `{"type":"update","before":{"camera":"cam2"},"after":{"camera":"cam2","label":"dog"}}`
	for _, c := range []struct {
		topic, payload string
		want           Topic
	}{
		{"frigate/available", "online", Topic{Kind: Available}},
		{"frigate/stats", "{}", Topic{Kind: StatsUpdate}},
		{"frigate/profile/state", "off", Topic{Kind: Profile}},
		{"frigate/profile/set", "off", Topic{}},
		{"frigate/onConnect", "", Topic{}},
		{"frigate/events", event, Topic{Camera: "cam2"}},
		{"frigate/reviews", `{"type":"new","after":{"camera":"cam1"}}`, Topic{Camera: "cam1"}},
		{"frigate/triggers", `{"name":"t","camera":"cam2"}`, Topic{Camera: "cam2"}},
		{"frigate/tracked_object_update", `{"id":"x"}`, Topic{}},
		{"frigate/camera_activity", `{"cam1":{},"cam2":{}}`, Topic{}},
		{"frigate/audio_detections", `{"cam1":{"bark":"1.5-x"}}`, Topic{}},
		{"frigate/events", "not json", Topic{}},
		{"frigate/cam1/dog", "1", Topic{Camera: "cam1"}},
		{"frigate/cam1/dog/active", "1", Topic{Camera: "cam1"}},
		{"frigate/cam1/audio/bark", "ON", Topic{Camera: "cam1"}},
		{"frigate/cam1/enabled/state", "ON", Topic{Camera: "cam1"}},
		{"frigate/cam1/dog/snapshot", "\xff\xd8", Topic{Kind: Snapshot, Camera: "cam1"}},
		{"frigate/cam1/audio/dBFS", "-40.1", Topic{Kind: DBFS, Camera: "cam1"}},
		{"frigate/cam1/audio/rms", "300", Topic{Kind: RMS, Camera: "cam1"}},
		{"frigate/cam2/status/detect", "online", Topic{Kind: Status, Camera: "cam2", Role: "detect"}},
		{"frigate/cam2/status/other", "online", Topic{Camera: "cam2"}},
		// Zone topics belong to the zone's camera.
		{"frigate/door1/dog", "1", Topic{Camera: "cam1"}},
		{"frigate/bowls2/dog/active", "0", Topic{Camera: "cam2"}},
		// A camera the sorter doesn't know yet: its shape still drops images
		// and compacts loudness.
		{"frigate/cam9/dog", "1", Topic{}},
		{"frigate/cam9/dog/snapshot", "\xff\xd8", Topic{Kind: Snapshot, Camera: "cam9"}},
		{"frigate/cam9/audio/dBFS", "-40", Topic{Kind: DBFS, Camera: "cam9"}},
		{"frigate/cam9/status/record", "offline", Topic{Kind: Status, Camera: "cam9", Role: "record"}},
		{"other/cam1/dog", "1", Topic{}},
	} {
		if got := s.Sort(c.topic, []byte(c.payload)); got != c.want {
			t.Errorf("%s: %+v, want %+v", c.topic, got, c.want)
		}
	}
}

func TestCheckCameraName(t *testing.T) {
	for name, ok := range map[string]bool{
		"cam1": true, "living_room": true, "Hall-2": true,
		"": false, "living room": false, "cam/1": false, "cam+": false, "events": false, "stats": false, "onConnect": false,
	} {
		if err := CheckCameraName(name); (err == nil) != ok {
			t.Errorf("%q: %v", name, err)
		}
	}
}

func TestParseStats(t *testing.T) {
	s, err := ParseStats([]byte(`{"cameras":{"cam1":{"camera_fps":5.02,"process_fps":5,"skipped_fps":0.1,"detection_fps":0.7,"pid":12}},
		"service":{"uptime":3600,"version":"0.18.3-a19e23a","storage":{}},"cpu_usages":{}}`))
	if err != nil || s.Cameras["cam1"] != (CameraStats{CameraFPS: 5.02, DetectionFPS: 0.7, SkippedFPS: 0.1}) ||
		s.Service.Uptime != 3600 || s.Service.Version != "0.18.3-a19e23a" {
		t.Errorf("%+v, %v", s, err)
	}
}
