package frigate

import (
	"testing"
	"time"
)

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
		{"frigate/events", event, Topic{Kind: Event, Camera: "cam2"}},
		{"frigate/reviews", `{"type":"new","after":{"camera":"cam1"}}`, Topic{Camera: "cam1"}},
		{"frigate/triggers", `{"name":"t","camera":"cam2"}`, Topic{Camera: "cam2"}},
		{"frigate/tracked_object_update", `{"id":"x"}`, Topic{}},
		{"frigate/camera_activity", `{"cam1":{},"cam2":{}}`, Topic{}},
		{"frigate/audio_detections", `{"cam1":{"bark":{"id":"1.5-x","score":0.9,"last_detection":1.5}}}`, Topic{Kind: AudioDetections}},
		{"frigate/events", "not json", Topic{Kind: Event}},
		{"frigate/cam1/dog", "1", Topic{Camera: "cam1"}},
		{"frigate/cam1/dog/active", "1", Topic{Camera: "cam1"}},
		{"frigate/cam1/audio/bark", "ON", Topic{Camera: "cam1"}},
		{"frigate/cam1/motion", "ON", Topic{Kind: Motion, Camera: "cam1"}},
		{"frigate/cam1/motion/state", "ON", Topic{Camera: "cam1"}},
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
		{"frigate/cam9/motion", "OFF", Topic{Kind: Motion, Camera: "cam9"}},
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

func TestCheckStreamName(t *testing.T) {
	for name, ok := range map[string]bool{
		"cam1": true, "living_room": true, "Hall-2": true, "events": true,
		"": false, "rtsp://cam/1": false, "exec:sh": false, "ffmpeg:cam1#video=h264": false, "cam 1": false, "../x": false,
	} {
		if err := CheckStreamName(name); (err == nil) != ok {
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

func TestParseEvent(t *testing.T) {
	m, err := ParseEvent([]byte(`{"before":{"id":"x"},"type":"end","after":{"id":"946900800.5-abc123","camera":"cam1",
		"label":"cat","frame_time":946900860.25,"end_time":946900861.0,"active":false,"stationary":true,
		"current_zones":["couch1"],"score":0.8}}`))
	a := m.After
	if err != nil || m.Type != "end" || a.ID != "946900800.5-abc123" || a.Camera != "cam1" || a.Label != "cat" ||
		a.FrameTime != 946900860.25 || a.EndTime == nil || *a.EndTime != 946900861 || a.Active ||
		len(a.CurrentZones) != 1 || a.CurrentZones[0] != "couch1" {
		t.Errorf("%+v, %v", m, err)
	}
	if m, _ := ParseEvent([]byte(`{"type":"update","after":{"end_time":null}}`)); m.After.EndTime != nil {
		t.Error("a null end_time was read as a time")
	}
}

func TestParseHeard(t *testing.T) {
	m, err := ParseHeard([]byte(`{"cam1":{"bark":{"id":"946900800.1-abcdef","score":0.83,"last_detection":946900802.4}},"cam2":{}}`))
	if err != nil || len(m) != 2 || len(m["cam2"]) != 0 ||
		m["cam1"]["bark"] != (HeardSound{ID: "946900800.1-abcdef", Score: 0.83, LastDetection: 946900802.4}) {
		t.Errorf("%+v, %v", m, err)
	}
}

func TestTime(t *testing.T) {
	if got, want := Time(946900800.475377), time.Date(2000, 1, 3, 12, 0, 0, 475377000, time.UTC); !got.Equal(want) {
		t.Errorf("%v, want %v", got, want)
	}
}
