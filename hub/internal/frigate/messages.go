package frigate

import (
	"encoding/json"
	"math"
	"time"
)

// EventMessage is a frigate/events message. Frigate 0.18 sends one when an
// object stops being a likely false positive ("new"), on a zone change, a
// switch between moving and still, a change of position, a better
// thumbnail, and at least once a minute ("update"), and when it stops
// tracking it ("end").
type EventMessage struct {
	Type  string        `json:"type"` // new, update, or end
	After TrackedObject `json:"after"`
}

// TrackedObject is the part of a tracked object the hub reads. Times are
// Frigate's, in seconds since the epoch.
type TrackedObject struct {
	ID           string   `json:"id"`
	Camera       string   `json:"camera"`
	Label        string   `json:"label"`
	FrameTime    float64  `json:"frame_time"`
	EndTime      *float64 `json:"end_time"`
	Active       bool     `json:"active"` // moving; Frigate calls a still object stationary
	CurrentZones []string `json:"current_zones"`
}

func ParseEvent(payload []byte) (EventMessage, error) {
	var m EventMessage
	err := json.Unmarshal(payload, &m)
	return m, err
}

// Heard is frigate/audio_detections, which Frigate 0.18 sends
// after each second of audio in which a camera heard something, and when a
// sound expires: for every camera with audio detection, the sounds it is
// hearing now.
type Heard map[string]map[string]HeardSound

type HeardSound struct {
	ID            string  `json:"id"` // Frigate's event for the sound
	Score         float64 `json:"score"`
	LastDetection float64 `json:"last_detection"` // seconds since the epoch
}

func ParseHeard(payload []byte) (Heard, error) {
	var m Heard
	err := json.Unmarshal(payload, &m)
	return m, err
}

// Time converts one of Frigate's times to a time.Time, to the microsecond.
func Time(seconds float64) time.Time {
	return time.UnixMicro(int64(math.Round(seconds * 1e6)))
}
