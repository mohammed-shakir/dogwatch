package ingest

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
)

// frigateEpoch is t0 in Frigate's seconds since the epoch.
const frigateEpoch = 946900800.0

// fixtureMsg is one line of a replay fixture: when the hub received the
// message, in milliseconds after t0, and the message. A JSON string payload
// is the message's text; any other JSON value is the message itself.
type fixtureMsg struct {
	Ms       int64           `json:"ms"`
	Topic    string          `json:"topic"`
	Retained bool            `json:"retained"`
	Payload  json.RawMessage `json:"payload"`
}

func (m fixtureMsg) payload() []byte {
	var s string
	if json.Unmarshal(m.Payload, &s) == nil {
		return []byte(s)
	}
	return m.Payload
}

// builder writes a scenario as the messages Frigate 0.18.3 would publish,
// from steps such as "appears", "walks", "lies still", "barks". Times are
// seconds after t0. Messages that carry Frigate's own times arrive a little
// after them, by a fixed pseudo-random delay, so topics interleave out of
// time order as they do live.
type builder struct {
	msgs    []fixtureMsg
	cameras []string
	audio   []string // cameras listening for sounds
	seed    uint32
	lag     float64                 // the next event's delay, when set
	motion  map[string][][2]float64 // camera → when it sees motion
	listen  map[string][][2]float64 // camera → when it reports background loudness
	hits    []hit
	down    map[string]float64 // camera → when it went offline
	statsTo float64
}

type hit struct {
	cam, label string
	at, lag    float64
	dbfs       float64
}

func newBuilder(cameras []string, audio ...string) *builder {
	b := &builder{cameras: cameras, audio: audio, seed: 7,
		motion: map[string][][2]float64{}, listen: map[string][][2]float64{}, down: map[string]float64{}}
	b.publish(0, "frigate/available", true, "online")
	for _, c := range cameras {
		roles := []string{"detect", "record"}
		if slices.Contains(audio, c) {
			roles = append(roles, "audio")
		}
		for _, role := range roles {
			b.publish(0, "frigate/"+c+"/status/"+role, false, "online")
		}
	}
	return b
}

// jitter is a fixed pseudo-random number between lo and hi.
func (b *builder) jitter(lo, hi float64) float64 {
	b.seed = b.seed*1664525 + 1013904223
	return math.Round((lo+(hi-lo)*float64(b.seed>>8)/(1<<24))*1000) / 1000
}

// id is one of Frigate's ids: the time, as Python prints it, and six random
// characters.
func (b *builder) id(s float64) string {
	const chars = "abcdefghijklmnopqrstuvwxyz0123456789"
	r := ""
	for range 6 {
		r += string(chars[int(b.jitter(0, 1)*1000)%len(chars)])
	}
	t := strconv.FormatFloat(ft(s), 'f', -1, 64)
	if !strings.Contains(t, ".") {
		t += ".0"
	}
	return t + "-" + r
}

// ft is a time in Frigate's seconds.
func ft(s float64) float64 { return math.Round((frigateEpoch+s)*1e6) / 1e6 }

func (b *builder) publish(recv float64, topic string, retained bool, payload any) {
	p, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	b.msgs = append(b.msgs, fixtureMsg{Ms: int64(math.Round(recv * 1000)), Topic: topic, Retained: retained, Payload: p})
}

// late makes the next event arrive this many seconds after its time.
func (b *builder) late(lag float64) *builder {
	b.lag = lag
	return b
}

func (b *builder) eventLag() float64 {
	if l := b.lag; l > 0 {
		b.lag = 0
		return l
	}
	return b.jitter(0.2, 1.5)
}

// stats are Frigate's reports every minute until to, which the engine
// ignores.
func (b *builder) stats(to float64) { b.statsTo = to }

// offline takes a camera offline: Frigate reports it, and the camera reports
// nothing more.
func (b *builder) offline(cam string, s float64) {
	b.down[cam] = s
	roles := []string{"detect", "record"}
	if slices.Contains(b.audio, cam) {
		roles = append(roles, "audio")
	}
	for _, role := range roles {
		b.publish(s, "frigate/"+cam+"/status/"+role, false, "offline")
	}
}

// status reports a camera's detection and recording as online, offline, or
// disabled.
func (b *builder) status(cam string, s float64, v string) {
	for _, role := range []string{"detect", "record"} {
		b.publish(s, "frigate/"+cam+"/status/"+role, false, v)
	}
}

// frigateStops shuts Frigate down. It says so, and nothing more comes from
// its cameras, not even the end of what they were tracking.
func (b *builder) frigateStops(s float64) { b.publish(s, "frigate/available", true, "stopped") }

// frigateStarts starts Frigate again. It republishes its retained state,
// including each camera's enabled/state ON from its config file, which the
// hub ignores. Its cameras report in separately.
func (b *builder) frigateStarts(s float64) {
	for _, c := range b.cameras {
		b.publish(s, "frigate/"+c+"/enabled/state", true, "ON")
	}
	b.publish(s, "frigate/profile/state", true, "none")
	b.publish(s, "frigate/available", true, "online")
}

// object is one object Frigate tracks.
type object struct {
	b                     *builder
	id, cam, label        string
	start                 float64
	moving                bool
	motionless, positions int
	last                  map[string]any // the previous message's "after"
}

// appear starts tracking an object, which Frigate reports once it is sure of
// it. New objects start out moving.
func (b *builder) appear(s float64, cam, label string) *object {
	o := &object{b: b, id: b.id(s), cam: cam, label: label, start: s, moving: true}
	o.last = o.dict(s, nil)
	o.last["false_positive"], o.last["top_score"], o.last["has_clip"], o.last["has_snapshot"] = true, 0.0, false, false
	o.send(s, "new", nil)
	b.publish(s+0.1, "frigate/"+cam+"/"+label, false, 1)
	b.publish(s+0.1, "frigate/"+cam+"/"+label+"/active", false, 1)
	return o
}

// dict is Frigate's description of the object at s.
func (o *object) dict(s float64, end *float64) map[string]any {
	x := 120 + int(s)%40
	box := []int{x, 300, x + 180, 420}
	region := []int{0, 120, 480, 600}
	snapshot := map[string]any{"frame_time": ft(o.start), "box": box, "area": 21600, "region": region,
		"score": 0.78, "attributes": []any{}, "current_estimated_speed": 0, "velocity_angle": 0, "path_data": []any{},
		"recognized_license_plate": nil, "recognized_license_plate_score": nil}
	var endTime any
	if end != nil {
		endTime = ft(*end)
	}
	return map[string]any{
		"id": o.id, "camera": o.cam, "frame_time": ft(s), "snapshot": snapshot,
		"label": o.label, "sub_label": nil, "top_score": 0.81, "false_positive": false,
		"start_time": ft(o.start), "end_time": endTime, "score": 0.79, "computed_score": 0.8,
		"box": box, "area": 21600, "ratio": 1.5, "region": region,
		"active": o.moving, "stationary": !o.moving, "motionless_count": o.motionless, "position_changes": o.positions,
		"current_zones": []string{}, "entered_zones": []string{}, "has_clip": true, "has_snapshot": true,
		"attributes": map[string]any{}, "current_attributes": []any{}, "pending_loitering": false,
		"max_severity": "detection", "current_estimated_speed": 0, "average_estimated_speed": 0, "velocity_angle": 0,
		"path_data": []any{}, "recognized_license_plate": nil, "score_history": []float64{0.72, 0.78, 0.79},
	}
}

func (o *object) send(s float64, typ string, end *float64) {
	after := o.dict(s, end)
	o.b.publish(s+o.b.eventLag(), "frigate/events", false, map[string]any{"type": typ, "before": o.last, "after": after})
	o.last = after
}

// walk moves the object from s to until: Frigate reports each change of
// position, here every 10 s, and the camera sees motion.
func (o *object) walk(s, until float64) *object {
	if !o.moving {
		o.moving, o.motionless = true, 0
		o.positions++
		o.send(s, "update", nil)
	}
	for t := s + 10; t < until; t += 10 {
		o.positions++
		o.send(t, "update", nil)
	}
	o.b.motion[o.cam] = append(o.b.motion[o.cam], [2]float64{s, until})
	return o
}

// still keeps the object still from s to until. Frigate marks it stationary
// after 10 s without movement (50 frames at 5 fps), then updates it once a
// minute.
func (o *object) still(s, until float64) *object {
	o.moving, o.motionless = false, 51
	t := s + 10
	o.send(t, "update", nil)
	for t += 60; t < until; t += 60 {
		o.motionless += 300
		o.send(t, "update", nil)
	}
	return o
}

// end stops tracking the object, as when Frigate loses it.
func (o *object) end(s float64) {
	e := s
	o.send(s, "end", &e)
	o.b.publish(s+0.1, "frigate/"+o.cam+"/"+o.label, false, 0)
	o.b.publish(s+0.1, "frigate/"+o.cam+"/"+o.label+"/active", false, 0)
}

// moved is motion on a camera with nothing tracked.
func (b *builder) moved(cam string, from, to float64) {
	b.motion[cam] = append(b.motion[cam], [2]float64{from, to})
}

// quiet is the loudness a camera reports while nothing is heard: every
// second in Frigate, every 5 s here to keep fixtures small.
func (b *builder) quiet(cam string, from, to float64) {
	b.listen[cam] = append(b.listen[cam], [2]float64{from, to})
}

// sound is n detections of a sound, every so many seconds from a time, at
// about a loudness.
func (b *builder) sound(cam, label string, from float64, n int, every, dbfs float64) {
	for i := range n {
		b.hits = append(b.hits, hit{cam: cam, label: label, at: from + float64(i)*every,
			lag: b.jitter(0.05, 0.3), dbfs: math.Round((dbfs+b.jitter(-3, 3))*10) / 10})
	}
}

// messages finishes the scenario and returns every message in the order the
// hub receives them. It adds motion on and off, with Frigate's 30 s off
// delay; the loudness and sound messages; and the minute reports.
func (b *builder) messages() []fixtureMsg {
	for _, cam := range sortedKeys(b.motion) {
		ws := b.motion[cam]
		slices.SortFunc(ws, func(x, y [2]float64) int { return cmp.Compare(x[0], y[0]) })
		for i := 0; i < len(ws); {
			from, to := ws[i][0], ws[i][1]
			for i++; i < len(ws) && ws[i][0] <= to+30; i++ {
				to = max(to, ws[i][1])
			}
			b.publish(from, "frigate/"+cam+"/motion", false, "ON")
			b.publish(to+30, "frigate/"+cam+"/motion", false, "OFF")
		}
	}
	b.sounds()
	for s := 0.0; s < b.statsTo; s += 60 {
		cams := map[string]any{}
		for _, c := range b.cameras {
			fps := 5.0
			if d, ok := b.down[c]; ok && s >= d {
				fps = 0
			}
			cams[c] = map[string]any{"camera_fps": fps, "process_fps": fps, "skipped_fps": 0.0, "detection_fps": fps / 10}
		}
		b.publish(s, "frigate/stats", false, map[string]any{"cameras": cams,
			"service": map[string]any{"uptime": int(s) + 3600, "version": "0.18.3"}})
	}
	slices.SortStableFunc(b.msgs, func(x, y fixtureMsg) int { return cmp.Compare(x.Ms, y.Ms) })
	return b.msgs
}

// sounds publishes what the listening cameras hear as Frigate 0.18.3 does:
// each camera's loudness, frigate/<camera>/audio/<label> ON at a sound's
// first detection and OFF 30 s after its last, and after each detection and
// each OFF, frigate/audio_detections with every sound every camera hears.
func (b *builder) sounds() {
	type current struct {
		ID            string  `json:"id"`
		Score         float64 `json:"score"`
		LastDetection float64 `json:"last_detection"`
	}
	heard := map[string]map[string]*current{}
	for _, cam := range b.audio {
		heard[cam] = map[string]*current{}
	}
	expire := func(until float64) {
		for {
			var cam, label string
			var at float64
			for _, c := range b.audio {
				for _, l := range sortedKeys(heard[c]) {
					if t := heard[c][l].LastDetection - frigateEpoch + 30; t <= until && (cam == "" || t < at) {
						cam, label, at = c, l, t
					}
				}
			}
			if cam == "" {
				return
			}
			delete(heard[cam], label)
			b.publish(at+0.5, "frigate/"+cam+"/audio/"+label, false, "OFF")
			b.publish(at+0.5, "frigate/audio_detections", false, heard)
		}
	}
	slices.SortStableFunc(b.hits, func(x, y hit) int { return cmp.Compare(x.at, y.at) })
	level := map[string]float64{} // camera → when it last reported a sound's loudness
	for _, h := range b.hits {
		expire(h.at)
		if t, ok := level[h.cam]; !ok || t != h.at {
			b.publish(h.at-0.02, "frigate/"+h.cam+"/audio/dBFS", false, h.dbfs)
			level[h.cam] = h.at
		}
		cur := heard[h.cam][h.label]
		if cur == nil {
			cur = &current{ID: b.id(h.at)}
			heard[h.cam][h.label] = cur
			b.publish(h.at+h.lag, "frigate/"+h.cam+"/audio/"+h.label, false, "ON")
		}
		cur.Score, cur.LastDetection = math.Round((0.8+b.jitter(0, 0.15))*1000)/1000, ft(h.at)
		b.publish(h.at+h.lag, "frigate/audio_detections", false, heard)
	}
	expire(math.Inf(1))
	for _, cam := range sortedKeys(b.listen) {
		for _, w := range b.listen[cam] {
			for s := w[0]; s < w[1]; s += 5 {
				near := slices.ContainsFunc(b.hits, func(h hit) bool { return h.cam == cam && math.Abs(h.at-s) < 2 })
				if !near {
					b.publish(s, "frigate/"+cam+"/audio/dBFS", false, math.Round((-65+b.jitter(-2, 2))*10)/10)
				}
			}
		}
	}
}

// repeat publishes again, at at, the last message on a topic received before
// it, as Frigate does for frigate/audio_detections when the hub reconnects.
func repeat(msgs []fixtureMsg, topic string, at float64) []fixtureMsg {
	ms := int64(math.Round(at * 1000))
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Topic == topic && msgs[i].Ms < ms {
			m := msgs[i]
			m.Ms = ms
			j, _ := slices.BinarySearchFunc(msgs, ms+1, func(x fixtureMsg, t int64) int { return cmp.Compare(x.Ms, t) })
			return slices.Insert(msgs, j, m)
		}
	}
	panic("nothing to repeat on " + topic)
}

func encodeFixture(msgs []fixtureMsg) []byte {
	var buf bytes.Buffer
	for _, m := range msgs {
		line, err := json.Marshal(m)
		if err != nil {
			panic(err)
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	return buf.Bytes()
}

func decodeFixture(data []byte) ([]fixtureMsg, error) {
	var msgs []fixtureMsg
	for i, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
		var m fixtureMsg
		if err := json.Unmarshal(line, &m); err != nil {
			return nil, fmt.Errorf("line %d: %w", i+1, err)
		}
		msgs = append(msgs, m)
	}
	return msgs, nil
}
