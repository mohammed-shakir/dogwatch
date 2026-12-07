package frigate

import (
	"encoding/json"
	"slices"
	"strings"
)

type Kind int

const (
	Other           Kind = iota // recorded as it is
	Snapshot                    // a JPEG of a detected object; never recorded
	RMS                         // per-second loudness as RMS; dropped, since dBFS carries it
	DBFS                        // per-second loudness; kept compact as an audio level
	StatsUpdate                 // every minute; becomes health samples
	Available                   // Frigate online, offline, or stopped
	Profile                     // the active profile, retained
	Status                      // a camera role's status: online, offline, or disabled
	Event                       // a tracked object started, changed, or ended
	AudioDetections             // the sounds every camera hears now, about once a second while one does
	Motion                      // a camera's motion started (ON) or stopped (OFF)
)

// Topic is a sorted topic: its kind, and the camera it is about, if known.
type Topic struct {
	Kind   Kind
	Camera string
	Role   string // for Status: audio, detect, or record
}

// Sorter sorts topics by the camera and zone names it knows. Camera and zone
// names share one topic level, so they must differ.
type Sorter struct {
	cameras map[string]bool
	zones   map[string]string // zone → its camera
}

func NewSorter(cameras []string, zones map[string]string) *Sorter {
	s := &Sorter{cameras: map[string]bool{}, zones: map[string]string{}}
	for _, c := range cameras {
		s.cameras[c] = true
	}
	for z, c := range zones {
		s.zones[z] = c
	}
	return s
}

// Sort sorts a topic. The shapes of snapshot and loudness topics are enough
// to drop or compact them, even for a camera the sorter doesn't know yet.
func (s *Sorter) Sort(topic string, payload []byte) Topic {
	rest, ok := strings.CutPrefix(topic, Prefix+"/")
	if !ok {
		return Topic{}
	}
	parts := strings.Split(rest, "/")
	first := parts[0]
	if slices.Contains(globalNames, first) {
		switch rest {
		case "available":
			return Topic{Kind: Available}
		case "stats":
			return Topic{Kind: StatsUpdate}
		case "profile/state":
			return Topic{Kind: Profile}
		case "events":
			return Topic{Kind: Event, Camera: payloadCamera(payload)}
		case "audio_detections":
			return Topic{Kind: AudioDetections}
		}
		return Topic{Camera: payloadCamera(payload)}
	}
	if len(parts) == 3 && parts[2] == "snapshot" {
		return Topic{Kind: Snapshot, Camera: first}
	}
	if len(parts) == 3 && parts[1] == "audio" && parts[2] == "rms" {
		return Topic{Kind: RMS, Camera: first}
	}
	if len(parts) == 3 && parts[1] == "audio" && parts[2] == "dBFS" {
		return Topic{Kind: DBFS, Camera: first}
	}
	if len(parts) == 2 && parts[1] == "motion" {
		return Topic{Kind: Motion, Camera: first}
	}
	if len(parts) == 3 && parts[1] == "status" && slices.Contains([]string{"audio", "detect", "record"}, parts[2]) {
		return Topic{Kind: Status, Camera: first, Role: parts[2]}
	}
	if s.cameras[first] {
		return Topic{Camera: first}
	}
	if c, ok := s.zones[first]; ok {
		return Topic{Camera: c}
	}
	return Topic{}
}

// payloadCamera finds the camera named in a JSON message about one camera,
// such as frigate/events. Messages about every camera name none.
func payloadCamera(payload []byte) string {
	if len(payload) == 0 || payload[0] != '{' {
		return ""
	}
	var m struct {
		Camera string `json:"camera"`
		After  struct {
			Camera string `json:"camera"`
		} `json:"after"`
		Before struct {
			Camera string `json:"camera"`
		} `json:"before"`
	}
	if json.Unmarshal(payload, &m) != nil {
		return ""
	}
	for _, c := range []string{m.Camera, m.After.Camera, m.Before.Camera} {
		if c != "" {
			return c
		}
	}
	return ""
}

// Stats is the part of frigate/stats, or /api/stats, that the hub keeps.
type Stats struct {
	Cameras map[string]CameraStats `json:"cameras"`
	Service struct {
		Uptime  int64  `json:"uptime"` // seconds
		Version string `json:"version"`
	} `json:"service"`
}

type CameraStats struct {
	CameraFPS    float64 `json:"camera_fps"`
	DetectionFPS float64 `json:"detection_fps"`
	SkippedFPS   float64 `json:"skipped_fps"`
}

func ParseStats(payload []byte) (*Stats, error) {
	var s Stats
	if err := json.Unmarshal(payload, &s); err != nil {
		return nil, err
	}
	return &s, nil
}
