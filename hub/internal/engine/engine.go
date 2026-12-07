// Package engine turns what the cameras report into his activity: one state
// at a time, fused into a single "where is he" across any number of cameras,
// sound episodes per camera, and each camera's outages. It is pure logic with
// no I/O and no clock.
// Time comes only from its inputs and from Advance, so a recorded day replays
// the same way every time.
package engine

import (
	"cmp"
	"slices"
	"sort"
	"time"
)

// Lateness is how long inputs wait before they are applied, so that messages
// from different topics, which arrive slightly out of order, are applied in
// the order they happened. An input later than that is applied as if it had
// just happened.
const Lateness = 3 * time.Second

// staleAfter ends a tracked object that hasn't been updated for this long, as
// of its last update. Frigate updates every tracked object at least once a
// minute, so silence this long means its end was lost or Frigate stopped.
const staleAfter = 2 * time.Minute

// levelWindow: a sound detection covers about the second of audio before it,
// so loudness reported within that second belongs to it.
const levelWindow = time.Second

type State string

const (
	NoData     State = "no_data" // a camera is down and no working camera has him
	NotVisible State = "not_visible"
	Resting    State = "resting"
	Active     State = "active"
)

type Sound string

const (
	Bark  Sound = "bark"
	Whine Sound = "whine"
	Howl  Sound = "howl"
)

// Cause is why a camera stopped working.
type Cause string

const (
	CameraOffline Cause = "offline"      // the camera itself: Frigate reports it offline or disabled
	FrigateDown   Cause = "frigate_down" // Frigate stopped, which stops every camera
	BrokerDown    Cause = "mqtt_down"    // the hub lost the broker, so it hears no camera
)

type InputKind int

const (
	Sighting   InputKind = iota + 1 // a tracked object that is him: a dog, or a cat, which models confuse with one
	Gone                            // a tracked object ended
	Motion                          // the camera started seeing motion
	SoundHeard                      // one detection, covering about a second of audio
	Level                           // the camera's loudness over about a second
	Coverage                        // a camera stopped or started working
)

// Input is one thing a camera reported.
type Input struct {
	Kind   InputKind
	At     time.Time
	Camera string
	Object string  // Sighting, Gone: the tracked object
	Moving bool    // Sighting, Gone: moving, rather than still
	Sound  Sound   // SoundHeard
	DBFS   float64 // Level
	// Coverage: why the camera stopped working, or empty when it works
	// again. An empty Camera means every camera.
	Cause Cause
}

// Settings are the thresholds, all of them settings in the database.
type Settings struct {
	RestAfter   time.Duration // still this long while visible: resting
	WakeAfter   time.Duration // moving this long while resting: active again
	HiddenAfter time.Duration // seen on no camera for this long: not visible
	SoundGap    time.Duration // no detection for this long ends a sound episode
}

type ChangeKind int

const (
	PeriodStarted ChangeKind = iota + 1
	PeriodEnded
	EpisodeStarted
	EpisodeEnded
	OutageStarted
	OutageEnded
)

// Change is one output. Ref numbers each period and episode, so its end can
// be matched to its start.
type Change struct {
	Kind   ChangeKind
	Ref    int64
	At     time.Time
	State  State  // PeriodStarted
	Camera string // PeriodStarted: where he is, empty when not visible; EpisodeStarted: the camera that heard it; OutageStarted: the camera
	Sound  Sound  // EpisodeStarted
	Cause  Cause  // OutageStarted

	// EpisodeStarted and EpisodeEnded: the detections so far, and the
	// loudness reported during them; nil when none was.
	Detections int
	PeakDBFS   *float64
	MeanDBFS   *float64
}

// Live is the current state, for the app.
type Live struct {
	On     bool      // a session is running
	State  State     // empty until the first state is decided
	Camera string    // where he is; empty when not visible
	Since  time.Time // when the state began
	Sounds []LiveSound
	Down   []string // the cameras not working, sorted
}

type LiveSound struct {
	Camera string
	Sound  Sound
	Since  time.Time
}

type Engine struct {
	set     Settings
	on      bool
	start   time.Time
	now     time.Time // everything up to here is applied
	queue   []Input   // waiting, in time order
	ref     int64
	out     []Change
	cameras map[string]*camera
	order   []string // camera names, sorted, so every pass is deterministic

	loc      string // where he is, or was last seen; empty before the first sighting
	state    State
	period   period
	episodes map[episodeKey]*episode

	// Coverage: gap is when a camera stopped working, zero while all work;
	// fresh is when they all worked again, or the start.
	gap, fresh time.Time
}

type period struct {
	ref    int64
	state  State
	camera string
	since  time.Time
}

type camera struct {
	objects   map[string]*object
	lastSeen  time.Time // the last sighting, or the end of the last object
	lastStill time.Time // the last time he was seen still
	motion    time.Time // the first start of motion after lastSeen, if any
	level     reading   // the last loudness
	down      Cause     // why it isn't working; empty while it works
	outage    int64     // the open outage's ref
}

type object struct {
	moving bool
	since  time.Time // when it last started or stopped moving
	at     time.Time // its last update
}

type reading struct {
	at   time.Time
	dbfs float64
}

type episodeKey struct {
	camera string
	sound  Sound
}

type episode struct {
	ref         int64
	start, last time.Time
	hits        int
	levels      levels // up to the last detection
	pending     levels // since the last detection; counted if another follows
}

type levels struct {
	sum, peak float64
	n         int
}

func (l *levels) add(v float64) {
	if l.n == 0 || v > l.peak {
		l.peak = v
	}
	l.sum += v
	l.n++
}

func (l *levels) merge(o levels) {
	if o.n == 0 {
		return
	}
	if l.n == 0 || o.peak > l.peak {
		l.peak = o.peak
	}
	l.sum += o.sum
	l.n += o.n
}

func (l levels) values() (peak, mean *float64) {
	if l.n == 0 {
		return nil, nil
	}
	p, m := l.peak, l.sum/float64(l.n)
	return &p, &m
}

// New returns an idle engine.
func New() *Engine { return &Engine{} }

// Start begins a session covering the cameras named, all taken to be working
// until a Coverage input says otherwise. Inputs from any other camera are
// ignored.
func (e *Engine) Start(at time.Time, set Settings, cameras []string) {
	*e = Engine{set: set, on: true, start: at, now: at, ref: e.ref, fresh: at,
		cameras: map[string]*camera{}, episodes: map[episodeKey]*episode{}}
	for _, name := range cameras {
		if e.cameras[name] == nil {
			e.cameras[name] = &camera{objects: map[string]*object{}}
			e.order = append(e.order, name)
		}
	}
	slices.Sort(e.order)
}

// On reports whether a session is running.
func (e *Engine) On() bool { return e.on }

// Add queues an input until Advance applies it. While idle, it is dropped.
func (e *Engine) Add(in Input) {
	everyCamera := in.Kind == Coverage && in.Camera == ""
	if !e.on || e.cameras[in.Camera] == nil && !everyCamera || in.At.Before(e.start) {
		return
	}
	i := sort.Search(len(e.queue), func(i int) bool { return e.queue[i].At.After(in.At) })
	e.queue = slices.Insert(e.queue, i, in)
}

// Advance applies, in time order, the inputs from up to Lateness before now,
// and the timers due by then.
func (e *Engine) Advance(now time.Time) []Change {
	if !e.on {
		return nil
	}
	e.applyUpTo(now.Add(-Lateness))
	return e.take()
}

// Stop applies everything queued up to at, ends the open period and outages
// at at and each open sound episode at its last detection, and goes idle.
func (e *Engine) Stop(at time.Time) []Change {
	if !e.on {
		return nil
	}
	e.applyUpTo(at)
	if e.period.ref != 0 {
		e.emit(Change{Kind: PeriodEnded, Ref: e.period.ref, At: maxTime(at, e.period.since)})
	}
	for _, k := range e.episodeKeys() {
		e.endEpisode(k)
	}
	for _, name := range e.order {
		if c := e.cameras[name]; c.outage != 0 {
			e.emit(Change{Kind: OutageEnded, Ref: c.outage, At: maxTime(at, e.now)})
		}
	}
	out := e.take()
	*e = Engine{ref: e.ref}
	return out
}

// Live returns the current state.
func (e *Engine) Live() Live {
	if !e.on {
		return Live{}
	}
	l := Live{On: true, State: e.period.state, Camera: e.period.camera, Since: e.period.since}
	for _, k := range e.episodeKeys() {
		l.Sounds = append(l.Sounds, LiveSound{Camera: k.camera, Sound: k.sound, Since: e.episodes[k].start})
	}
	for _, name := range e.order {
		if e.cameras[name].down != "" {
			l.Down = append(l.Down, name)
		}
	}
	return l
}

func (e *Engine) take() []Change {
	out := e.out
	e.out = nil
	return out
}

func (e *Engine) emit(c Change) { e.out = append(e.out, c) }

func (e *Engine) applyUpTo(t time.Time) {
	n := 0
	for n < len(e.queue) && !e.queue[n].At.After(t) {
		e.apply(e.queue[n])
		n++
	}
	e.queue = slices.Delete(e.queue, 0, n)
	if t.After(e.now) {
		e.tick(t)
	}
}

func (e *Engine) apply(in Input) {
	at := maxTime(in.At, e.now)
	e.tick(at)
	c := e.cameras[in.Camera]
	switch in.Kind {
	case Sighting:
		// A camera that isn't working sees nothing, whatever arrives late.
		if c.down == "" {
			c.sight(in.Object, in.Moving, at)
		}
	case Gone:
		if c.down == "" {
			c.gone(in.Object, in.Moving, at)
		}
	case Motion:
		if c.down == "" && !c.motion.After(c.lastSeen) {
			c.motion = at
		}
	case Coverage:
		if in.Camera != "" {
			e.cover(in.Camera, in.Cause, at)
			break
		}
		for _, name := range e.order {
			e.cover(name, in.Cause, at)
		}
	case SoundHeard:
		e.heard(in.Camera, in.Sound, at)
	case Level:
		e.level(in.Camera, in.DBFS, at)
	}
	e.decide(at)
}

// tick moves time to t: objects gone silent end, quiet episodes end, and
// states whose timers ran out change.
func (e *Engine) tick(t time.Time) {
	e.now = t
	for _, name := range e.order {
		c := e.cameras[name]
		for _, id := range sortedKeys(c.objects) {
			if o := c.objects[id]; t.Sub(o.at) >= staleAfter {
				c.gone(id, o.moving, o.at)
			}
		}
	}
	for _, k := range e.episodeKeys() {
		if t.Sub(e.episodes[k].last) > e.set.SoundGap {
			e.endEpisode(k)
		}
	}
	e.decide(t)
}

func (c *camera) sight(id string, moving bool, at time.Time) {
	o := c.objects[id]
	switch {
	case o == nil:
		o = &object{moving: moving, since: at}
		c.objects[id] = o
	case o.moving != moving:
		o.moving, o.since = moving, at
	}
	o.at = at
	c.seen(moving, at)
}

func (c *camera) gone(id string, moving bool, at time.Time) {
	delete(c.objects, id)
	c.seen(moving, at)
}

func (c *camera) seen(moving bool, at time.Time) {
	c.lastSeen = maxTime(c.lastSeen, at)
	if !moving {
		c.lastStill = maxTime(c.lastStill, at)
	}
}

// movement reports whether anything he is tracked as on the camera moves,
// and since when: the earliest start among moving objects, or else the latest
// stop among still ones.
func (c *camera) movement() (moving bool, since time.Time) {
	for _, o := range c.objects {
		switch {
		case o.moving && (!moving || o.since.Before(since)):
			moving, since = true, o.since
		case !o.moving && !moving && o.since.After(since):
			since = o.since
		}
	}
	return moving, since
}

// decide updates where he is and his state. Transitions are dated to when
// their cause began, not to when a timer confirmed it. While a camera isn't
// working, his state stands only if a working camera has him; otherwise it
// is no data, never not visible or resting.
func (e *Engine) decide(t time.Time) {
	if c := e.cameras[e.loc]; c == nil || len(c.objects) == 0 {
		if seen := e.lastSeenCamera(); seen != "" && seen != e.loc {
			e.loc = seen
			e.handover(t)
		}
	}
	c := e.cameras[e.loc]
	if c != nil && len(c.objects) > 0 {
		moving, since := c.movement()
		switch e.state {
		case "":
			e.enter(Active, e.loc, e.start)
		case NotVisible, NoData:
			e.enter(Active, e.loc, t)
		case Active:
			if !moving && t.Sub(since) >= e.set.RestAfter {
				e.enter(Resting, e.loc, since)
			}
		case Resting:
			if moving && t.Sub(since) >= e.set.WakeAfter {
				e.enter(Active, e.loc, since)
			}
		}
		return
	}
	if !e.gap.IsZero() {
		e.unseenInGap(t, c)
		return
	}
	switch e.state {
	case "", NoData:
		if t.Sub(e.fresh) >= e.set.HiddenAfter {
			e.enter(NotVisible, "", e.fresh)
		}
	case Active:
		if t.Sub(c.lastSeen) >= e.set.HiddenAfter {
			e.enter(NotVisible, "", c.lastSeen)
		}
	case Resting:
		// If he was last seen lying still and nothing has moved since, he
		// still counts as resting. Motion starts the usual wait.
		from := c.lastSeen
		if !c.lastStill.Before(c.lastSeen) {
			if !c.motion.After(c.lastSeen) {
				return
			}
			from = c.motion
		}
		if t.Sub(from) >= e.set.HiddenAfter {
			e.enter(NotVisible, "", from)
		}
	}
}

// unseenInGap decides while a camera isn't working and no working camera
// has him. Where the state would turn to not visible, it turns to no data,
// never earlier than the gap began; and resting isn't held, since a camera
// that isn't working can't tell whether he moved.
func (e *Engine) unseenInGap(t time.Time, c *camera) {
	switch e.state {
	case "", NotVisible:
		e.enter(NoData, "", maxTime(e.start, e.gap))
	case Active, Resting:
		if t.Sub(c.lastSeen) >= e.set.HiddenAfter {
			e.enter(NoData, "", maxTime(c.lastSeen, e.gap))
		}
	}
}

// cover records whether a camera works. A camera that stops loses what it
// tracked; one that starts again finds him afresh.
func (e *Engine) cover(name string, cause Cause, at time.Time) {
	c := e.cameras[name]
	switch {
	case cause != "" && c.down == "":
		c.down = cause
		clear(c.objects)
		e.ref++
		c.outage = e.ref
		e.emit(Change{Kind: OutageStarted, Ref: e.ref, At: at, Camera: name, Cause: cause})
		if e.gap.IsZero() {
			e.gap = at
		}
	case cause == "" && c.down != "":
		c.down = ""
		e.emit(Change{Kind: OutageEnded, Ref: c.outage, At: at})
		c.outage = 0
		if !slices.ContainsFunc(e.order, func(n string) bool { return e.cameras[n].down != "" }) {
			e.gap, e.fresh = time.Time{}, at
		}
	}
}

// handover moves the open period to the camera that now sees him. Seen
// moving there, he is active; otherwise his state carries over, as when two
// cameras overlap.
func (e *Engine) handover(t time.Time) {
	if e.state != Active && e.state != Resting {
		return
	}
	state := e.state
	if moving, _ := e.cameras[e.loc].movement(); moving {
		state = Active
	}
	e.enter(state, e.loc, t)
}

// lastSeenCamera is the camera that sees him now and saw him last, or empty.
func (e *Engine) lastSeenCamera() string {
	best := ""
	for _, name := range e.order {
		c := e.cameras[name]
		if len(c.objects) > 0 && (best == "" || c.lastSeen.After(e.cameras[best].lastSeen)) {
			best = name
		}
	}
	return best
}

// enter ends the open period and starts one for the new state at from, which
// is never before the open period began.
func (e *Engine) enter(s State, cam string, from time.Time) {
	if e.period.ref != 0 {
		if s == e.period.state && cam == e.period.camera {
			return
		}
		from = maxTime(from, e.period.since)
		e.emit(Change{Kind: PeriodEnded, Ref: e.period.ref, At: from})
	}
	e.ref++
	e.period = period{ref: e.ref, state: s, camera: cam, since: from}
	e.state = s
	e.emit(Change{Kind: PeriodStarted, Ref: e.ref, At: from, State: s, Camera: cam})
}

func (e *Engine) heard(cam string, s Sound, at time.Time) {
	k := episodeKey{cam, s}
	// tick has already ended an episode quiet for longer than SoundGap.
	if ep := e.episodes[k]; ep != nil {
		ep.hits++
		ep.last = at
		ep.levels.merge(ep.pending)
		ep.pending = levels{}
		return
	}
	e.ref++
	ep := &episode{ref: e.ref, start: at, last: at, hits: 1}
	if l := e.cameras[cam].level; !l.at.IsZero() && !l.at.Before(at.Add(-levelWindow)) {
		ep.levels.add(l.dbfs)
	}
	e.episodes[k] = ep
	peak, mean := ep.levels.values()
	e.emit(Change{Kind: EpisodeStarted, Ref: ep.ref, At: at, Camera: cam, Sound: s,
		Detections: 1, PeakDBFS: peak, MeanDBFS: mean})
}

func (e *Engine) level(cam string, dbfs float64, at time.Time) {
	e.cameras[cam].level = reading{at: at, dbfs: dbfs}
	for k, ep := range e.episodes {
		if k.camera == cam {
			ep.pending.add(dbfs)
		}
	}
}

// endEpisode ends an episode at its last detection.
func (e *Engine) endEpisode(k episodeKey) {
	ep := e.episodes[k]
	delete(e.episodes, k)
	peak, mean := ep.levels.values()
	e.emit(Change{Kind: EpisodeEnded, Ref: ep.ref, At: ep.last, Detections: ep.hits, PeakDBFS: peak, MeanDBFS: mean})
}

func (e *Engine) episodeKeys() []episodeKey {
	keys := make([]episodeKey, 0, len(e.episodes))
	for k := range e.episodes {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b episodeKey) int {
		return cmp.Or(cmp.Compare(a.camera, b.camera), cmp.Compare(a.sound, b.sound))
	})
	return keys
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func maxTime(a, b time.Time) time.Time {
	if b.After(a) {
		return b
	}
	return a
}
