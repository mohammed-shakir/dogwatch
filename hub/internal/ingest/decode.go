package ingest

import (
	"slices"
	"strconv"
	"strings"
	"time"

	"dogwatch/hub/internal/engine"
	"dogwatch/hub/internal/frigate"
)

// The object labels that count as him: generic models often take a dog for
// a cat.
var dogLabels = []string{"dog", "cat"}

// Frigate's audio labels for the sounds the engine follows.
var soundLabels = map[string]engine.Sound{"bark": engine.Bark, "whimper_dog": engine.Whine, "howl": engine.Howl}

// Decoder turns Frigate's messages into the engine's inputs, stamped with
// Frigate's own times where a message has one. It keeps only each sound's
// last detection time, because frigate/audio_detections repeats every
// camera's current sounds whenever any camera hears something.
type Decoder struct {
	heard map[string]map[string]float64 // camera → label → last detection
}

func (d *Decoder) Decode(at time.Time, t frigate.Topic, retained bool, payload []byte) []engine.Input {
	switch t.Kind {
	case frigate.Event:
		m, err := frigate.ParseEvent(payload)
		o := m.After
		if err != nil || o.ID == "" || o.Camera == "" || !slices.Contains(dogLabels, o.Label) {
			return nil
		}
		in := engine.Input{Kind: engine.Sighting, At: frigateTime(o.FrameTime, at), Camera: o.Camera, Object: o.ID, Moving: o.Active}
		if m.Type == "end" {
			in.Kind = engine.Gone
			if o.EndTime != nil {
				in.At = frigateTime(*o.EndTime, at)
			}
		}
		return []engine.Input{in}
	case frigate.AudioDetections:
		m, err := frigate.ParseHeard(payload)
		if err != nil {
			return nil
		}
		return d.sounds(m)
	case frigate.DBFS:
		v, err := strconv.ParseFloat(strings.TrimSpace(string(payload)), 64)
		if err != nil {
			return nil
		}
		return []engine.Input{{Kind: engine.Level, At: at, Camera: t.Camera, DBFS: v}}
	case frigate.Motion:
		// Only a start of motion counts; a retained value is old news.
		if retained || string(payload) != "ON" {
			return nil
		}
		return []engine.Input{{Kind: engine.Motion, At: at, Camera: t.Camera}}
	case frigate.Status:
		// A camera works while its detection runs. Frigate repeats the status
		// every few seconds while the camera is enabled.
		if t.Role != "detect" {
			return nil
		}
		switch string(payload) {
		case "online":
			return []engine.Input{{Kind: engine.Coverage, At: at, Camera: t.Camera}}
		case "offline", "disabled":
			return []engine.Input{{Kind: engine.Coverage, At: at, Camera: t.Camera, Cause: engine.CameraOffline}}
		}
	case frigate.Available:
		// Frigate going away stops every camera; each comes back as it
		// reports in again.
		if v := string(payload); v == "offline" || v == "stopped" {
			return []engine.Input{{Kind: engine.Coverage, At: at, Cause: engine.FrigateDown}}
		}
	}
	return nil
}

// sounds returns the detections that are new since the last message.
func (d *Decoder) sounds(m frigate.Heard) []engine.Input {
	if d.heard == nil {
		d.heard = map[string]map[string]float64{}
	}
	var ins []engine.Input
	for _, cam := range sortedKeys(m) {
		for _, label := range sortedKeys(m[cam]) {
			s, ok := soundLabels[label]
			last := m[cam][label].LastDetection
			if !ok || last <= d.heard[cam][label] {
				continue
			}
			if d.heard[cam] == nil {
				d.heard[cam] = map[string]float64{}
			}
			d.heard[cam][label] = last
			ins = append(ins, engine.Input{Kind: engine.SoundHeard, At: frigate.Time(last), Camera: cam, Sound: s})
		}
	}
	return ins
}

// frigateTime is one of Frigate's times, or at if the message had none.
func frigateTime(seconds float64, at time.Time) time.Time {
	if seconds <= 0 {
		return at
	}
	return frigate.Time(seconds)
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
