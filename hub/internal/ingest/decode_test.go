package ingest

import (
	"fmt"
	"testing"
	"time"

	"dogwatch/hub/internal/engine"
	"dogwatch/hub/internal/frigate"
)

func decoded(ins []engine.Input) string {
	s := ""
	for _, in := range ins {
		s += fmt.Sprintf("[%d %s %s %s %v %s %g%s]", in.Kind, in.At.Sub(t0), in.Camera, in.Object, in.Moving, in.Sound, in.DBFS, in.Cause)
	}
	return s
}

func TestDecode(t *testing.T) {
	sorter := frigate.NewSorter([]string{"cam1", "cam2"}, nil)
	var d Decoder
	at := t0.Add(time.Minute) // when the hub received it
	for _, c := range []struct {
		topic, payload string
		retained       bool
		want           string
	}{
		// Frigate's own times: t0 is 946900800 in Frigate's seconds.
		{"frigate/events", `{"type":"new","before":{},"after":{"id":"a","camera":"cam1","label":"dog","frame_time":946900801.5,"end_time":null,"active":true}}`, false,
			"[1 1.5s cam1 a true  0]"},
		{"frigate/events", `{"type":"update","after":{"id":"b","camera":"cam2","label":"cat","frame_time":946900802,"active":false}}`, false,
			"[1 2s cam2 b false  0]"},
		{"frigate/events", `{"type":"end","after":{"id":"b","camera":"cam2","label":"cat","frame_time":946900802,"end_time":946900803.25,"active":false}}`, false,
			"[2 3.25s cam2 b false  0]"},
		// An end without an end time ends at its frame; without either, when it arrived.
		{"frigate/events", `{"type":"end","after":{"id":"c","camera":"cam1","label":"dog","frame_time":946900804}}`, false,
			"[2 4s cam1 c false  0]"},
		{"frigate/events", `{"type":"update","after":{"id":"c","camera":"cam1","label":"dog","active":true}}`, false,
			"[1 1m0s cam1 c true  0]"},
		// Not him, or not an event.
		{"frigate/events", `{"type":"new","after":{"id":"p","camera":"cam1","label":"person","frame_time":946900801}}`, false, ""},
		{"frigate/events", `{"type":"new","after":{"camera":"cam1","label":"dog","frame_time":946900801}}`, false, ""},
		{"frigate/events", `not json`, false, ""},
		{"frigate/cam1/dog", `1`, false, ""},
		{"frigate/cam1/audio/bark", `ON`, false, ""},
		// Loudness and motion arrive without times of their own.
		{"frigate/cam1/audio/dBFS", `-42.5`, false, "[5 1m0s cam1  false  -42.5]"},
		{"frigate/cam1/audio/dBFS", `loud`, false, ""},
		{"frigate/cam2/motion", `ON`, false, "[3 1m0s cam2  false  0]"},
		{"frigate/cam2/motion", `ON`, true, ""},
		{"frigate/cam2/motion", `OFF`, false, ""},
		// Coverage: a camera's detection status, and Frigate's own.
		{"frigate/cam1/status/detect", `online`, false, "[6 1m0s cam1  false  0]"},
		{"frigate/cam1/status/detect", `disabled`, false, "[6 1m0s cam1  false  0offline]"},
		{"frigate/cam2/status/detect", `offline`, false, "[6 1m0s cam2  false  0offline]"},
		{"frigate/cam2/status/record", `offline`, false, ""},
		{"frigate/cam2/status/audio", `online`, false, ""},
		{"frigate/available", `stopped`, false, "[6 1m0s   false  0frigate_down]"},
		{"frigate/available", `offline`, true, "[6 1m0s   false  0frigate_down]"},
		{"frigate/available", `online`, true, ""},
		// Frigate republishes this from its config file, whatever the profile.
		{"frigate/cam1/enabled/state", `ON`, true, ""},
		// Sounds: each detection once, however often it is repeated.
		{"frigate/audio_detections", `{"cam1":{"bark":{"id":"x","score":0.9,"last_detection":946900810.5},"speech":{"id":"y","score":0.9,"last_detection":946900810.5}},"cam2":{}}`, false,
			"[4 10.5s cam1  false bark 0]"},
		{"frigate/audio_detections", `{"cam1":{"bark":{"id":"x","score":0.8,"last_detection":946900810.5}},"cam2":{"whimper_dog":{"id":"z","score":0.85,"last_detection":946900811}}}`, false,
			"[4 11s cam2  false whine 0]"},
		{"frigate/audio_detections", `{"cam1":{"bark":{"id":"x","score":0.8,"last_detection":946900811.5},"howl":{"id":"h","score":0.9,"last_detection":946900811.5}},"cam2":{}}`, false,
			"[4 11.5s cam1  false bark 0][4 11.5s cam1  false howl 0]"},
		// The repeat Frigate sends when the hub reconnects adds nothing.
		{"frigate/audio_detections", `{"cam1":{"bark":{"id":"x","score":0.8,"last_detection":946900811.5}}}`, false, ""},
		{"frigate/audio_detections", `[]`, false, ""},
	} {
		got := decoded(d.Decode(at, sorter.Sort(c.topic, []byte(c.payload)), c.retained, []byte(c.payload)))
		if got != c.want {
			t.Errorf("%s %s: %s, want %s", c.topic, c.payload, got, c.want)
		}
	}
}

func TestIngestSendsInputs(t *testing.T) {
	st, _ := openStore(t)
	inputs := make(chan engine.Input, 1)
	in := New(Options{Store: st, Now: (&clock{t: t0}).now, Inputs: inputs})
	var b batch
	for range 2 {
		in.handle(received{at: t0, topic: "frigate/cam1/motion", payload: []byte("ON")}, &b)
	}
	if got := decoded([]engine.Input{<-inputs}); got != "[3 0s cam1  false  0]" {
		t.Errorf("sent %s", got)
	}
	if s := in.State(); s.InputsDropped != 1 || len(b.msgs) != 2 {
		t.Errorf("%d inputs dropped, %d recorded; want 1 and 2", s.InputsDropped, len(b.msgs))
	}
}

// Losing the broker means no camera can be heard.
func TestLostBrokerStopsCoverage(t *testing.T) {
	st, _ := openStore(t)
	inputs := make(chan engine.Input, 1)
	in := New(Options{Store: st, Now: (&clock{t: t0}).now, Inputs: inputs})
	in.lost(nil, nil)
	if x := <-inputs; x.Kind != engine.Coverage || x.Cause != engine.BrokerDown || x.Camera != "" {
		t.Errorf("sent %+v, want coverage lost on every camera", x)
	}
}
