package app

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"dogwatch/hub/internal/frigate"
	"dogwatch/hub/internal/ingest"
	"dogwatch/hub/internal/push"
	"dogwatch/hub/internal/store"
	"dogwatch/hub/internal/web"
)

// Monitoring's states, as the Live view shows them.
const (
	monitoringOff        = "off"
	monitoringTurningOn  = "turning_on"
	monitoringOn         = "on"
	monitoringTurningOff = "turning_off"
)

// How long Frigate has to confirm a switch before both phones hear it is
// late, and how often a command it hasn't answered is sent again. Like the
// engine's reorder window, they describe Frigate, not the dog, so they
// aren't settings.
const (
	switchWithin = time.Minute
	resumeWithin = 5 * time.Minute // when the hub starts, Frigate may be starting too
	resendEvery  = 15 * time.Second
	// A running camera reports at least every 10 s (Frigate's ffmpeg
	// retry_interval); a camera that starts disabled never reports.
	hearWithin = 15 * time.Second
	watchEvery = 10 * time.Second // how often go2rtc's streams are read while off
)

// frigateSwitch is what switching needs from Frigate.
type frigateSwitch interface {
	SetProfile(profile string) error
	State() ingest.State
	Config(ctx context.Context) (*frigate.Config, error)
	ConnectedStreams(ctx context.Context) ([]string, error)
}

// frigateLink reaches Frigate through the broker and its API.
type frigateLink struct {
	*ingest.Ingest
	*frigate.Client
}

// engineSwitch starts and stops the activity engine.
type engineSwitch interface {
	begin(ctx context.Context, at time.Time, session int64, cameras, down []string)
	end(ctx context.Context, at time.Time)
}

// refusal is a switch that won't happen, in words for the person who asked.
type refusal string

func (r refusal) Error() string { return string(r) }

type toggle struct {
	user int64
	on   bool
	done chan error
}

// monitoring turns monitoring on and off. Frigate switches every camera with
// its "off" profile: the hub sends the profile, confirms the switch from what
// Frigate reports, and then keeps Frigate in step with the last request. The
// request outlives a restart in the database, where the latest session says
// whether monitoring is meant to be on.
type monitoring struct {
	st     *store.Store
	now    func() time.Time
	fr     frigateSwitch
	eng    engineSwitch
	notify func(push.Message)
	feed   *liveFeed
	reqs   chan toggle
	// The live streams, which play only while monitoring is confirmed on;
	// nil without go2rtc.
	viewers *viewers

	// Only run's goroutine touches these.
	on        bool           // what was asked for last
	confirmed bool           // Frigate reports it done
	session   int64          // the session turning on, on, or turning off; 0 if none
	by        int64          // who asked; 0: the hub
	cameras   []store.Camera // the registry when it was asked
	deadline  time.Time
	sentAt    time.Time // the last command for this switch; zero if none went out
	late      bool      // both phones heard that the switch is late
	problem   string    // why it hasn't happened yet, as a sentence
	resumed   bool      // a turn-on the hub carries on after a restart; it never gives up
	watchedAt time.Time // when go2rtc's streams were last read while off
	onAt      time.Time // when monitoring was confirmed on
	hearing   bool      // the session's cameras that should hear have been checked
}

func newMonitoring(st *store.Store, fr frigateSwitch, eng engineSwitch, notify func(push.Message), feed *liveFeed) *monitoring {
	return &monitoring{st: st, now: time.Now, fr: fr, eng: eng, notify: notify, feed: feed, reqs: make(chan toggle)}
}

// Request asks for monitoring on or off for an account. Its error is for
// that person to read.
func (m *monitoring) Request(ctx context.Context, user int64, on bool) error {
	t := toggle{user: user, on: on, done: make(chan error, 1)}
	// Live streams close first, here, so off never waits for the switch to
	// finish what it is doing to close them.
	if !on {
		m.viewers.beginOff()
	}
	select {
	case m.reqs <- t:
	case <-ctx.Done():
		if !on {
			m.viewers.endOff()
		}
		return ctx.Err()
	}
	select {
	case err := <-t.done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *monitoring) run(ctx context.Context) {
	m.resume(ctx)
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		m.check(ctx)
		select {
		case <-ctx.Done():
			m.stop(ctx)
			return
		case r := <-m.reqs:
			err := m.request(ctx, r.user, r.on)
			if !r.on {
				// Handled: the state alone decides who may watch now.
				m.viewers.endOff()
			}
			r.done <- err
		case <-t.C:
		}
	}
}

// resume picks up where the last hub left off. A session it left running
// ends, at its last health sample if it stopped without ending it, and the
// hub starts a new one; a switch it left under way goes on. When the hub
// can't tell, monitoring is off, and both phones hear it.
func (m *monitoring) resume(ctx context.Context) {
	now := m.now()
	m.switchTo(false, now, 0, now.Add(resumeWithin))
	if err := m.refreshCameras(ctx); err != nil {
		m.notResumed(ctx, "reading the camera registry", err)
		return
	}
	last, ok, err := m.st.LatestMonitoring(ctx)
	if err != nil {
		m.notResumed(ctx, "reading the monitoring sessions", err)
		return
	}
	switch {
	case !ok:
	case last.Open() && !last.EndRequestedAt.IsZero():
		m.session, m.by = last.ID, last.EndRequestedBy
	case last.Open() && last.StartedAt.IsZero():
		m.on, m.session, m.by, m.resumed = true, last.ID, last.StartedBy, true
	case last.ResumesOn():
		if last.Open() {
			if err := m.st.EndMonitoring(ctx, last.ID, time.Time{}, "hub_down"); err != nil {
				m.notResumed(ctx, "ending the last session", err)
				return
			}
		}
		id, err := m.st.RequestMonitoring(ctx, now, 0, cameraIDs(active(m.cameras)))
		if err != nil {
			m.notResumed(ctx, "starting a session", err)
			return
		}
		m.on, m.session, m.resumed = true, id, true
	}
}

// notResumed leaves monitoring off when the hub can't tell how it was.
func (m *monitoring) notResumed(ctx context.Context, what string, err error) {
	if ctx.Err() != nil {
		return // the hub is stopping
	}
	slog.Error(what+" failed", "err", err)
	m.notify(notice("Monitoring couldn't be restored after the hub restarted, so it is off. Turn it on again if it should be on."))
}

// stop ends a running session as the hub shuts down. Frigate's cameras stay
// on: the next hub resumes.
func (m *monitoring) stop(ctx context.Context) {
	if !m.on || !m.confirmed {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := m.st.EndMonitoring(ctx, m.session, m.now(), "restart"); err != nil {
		slog.Error("ending the session failed", "err", err)
	}
}

func (m *monitoring) request(ctx context.Context, user int64, on bool) error {
	now := m.now()
	switch {
	case on && m.on && m.confirmed:
		return refusal("Monitoring is already on.")
	case on && m.on:
		return refusal("Monitoring is already turning on.")
	case on && !m.confirmed:
		return refusal("Monitoring is still turning off. Try again once it is off.")
	case !on && !m.on && m.confirmed:
		return refusal("Monitoring is already off.")
	case !on && !m.on:
		return refusal("Monitoring is already turning off.")
	case on:
		return m.turnOn(ctx, now, user)
	}
	if err := m.st.RequestMonitoringEnd(ctx, m.session, now, user); err != nil {
		return m.failed("recording the request", err)
	}
	if m.confirmed {
		m.eng.end(ctx, now)
	}
	m.switchTo(false, now, user, now.Add(switchWithin))
	m.viewers.allow(nil)
	return nil
}

// turnOn first checks that Frigate could turn every camera off again.
func (m *monitoring) turnOn(ctx context.Context, now time.Time, user int64) error {
	if err := m.refreshCameras(ctx); err != nil {
		return m.failed("reading the camera registry", err)
	}
	cams := active(m.cameras)
	if len(cams) == 0 {
		return refusal("Monitoring can't turn on: no camera is active.")
	}
	if p := frigateProblem(m.fr.State()); p != "" {
		return refusal("Monitoring can't turn on. " + p)
	}
	cfgCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	cfg, err := m.fr.Config(cfgCtx)
	cancel()
	if err != nil {
		return refusal("Monitoring can't turn on: Frigate's config couldn't be read.")
	}
	if p := offProblems(cfg, cams); p != "" {
		return refusal("Monitoring can't turn on. " + p)
	}
	id, err := m.st.RequestMonitoring(ctx, now, user, cameraIDs(cams))
	if err != nil {
		return m.failed("recording the request", err)
	}
	m.switchTo(true, now, user, now.Add(switchWithin))
	m.session = id
	return nil
}

func (m *monitoring) failed(what string, err error) error {
	slog.Error(what+" failed", "err", err)
	return refusal("The switch couldn't be recorded. Try again.")
}

func (m *monitoring) switchTo(on bool, now time.Time, by int64, deadline time.Time) {
	m.on, m.confirmed, m.by, m.deadline = on, false, by, deadline
	m.sentAt, m.late, m.problem, m.resumed, m.hearing = time.Time{}, false, "", false, false
}

func (m *monitoring) check(ctx context.Context) {
	now := m.now()
	s := m.fr.State()
	if m.on {
		m.checkOn(ctx, now, s)
	} else {
		m.checkOff(ctx, now, s)
	}
	state := monitoringOff
	switch {
	case m.on && m.confirmed:
		state = monitoringOn
	case m.on:
		state = monitoringTurningOn
	case !m.confirmed:
		state = monitoringTurningOff
	}
	// Only the session's cameras can be watched, only while it is on, and
	// only by a hub that plays live video.
	var watchable []store.Camera
	var cams []web.LiveCamera
	if state == monitoringOn && m.viewers != nil {
		watchable = active(m.cameras)
		for _, c := range watchable {
			cams = append(cams, web.LiveCamera{ID: c.ID, Name: c.Name})
		}
	}
	m.viewers.allow(watchable)
	m.feed.update(func(v *web.LiveView) { v.Monitoring, v.Problem, v.Cameras = state, m.problem, cams })
}

// Monitoring is on once Frigate has dropped the "off" profile and every
// camera sends pictures. When time is up, a camera without pictures yet is
// down from the start; if Frigate never switched, the request failed. The
// hub never gives up on a session it resumes itself.
func (m *monitoring) checkOn(ctx context.Context, now time.Time, s ingest.State) {
	up := s.Broker && s.Frigate == "online"
	switched := up && s.Profile == "none"
	if m.confirmed {
		m.problem = ""
		if up && s.Profile != "" && s.Profile != "none" {
			m.problem = "Frigate turned its cameras off. The hub is turning them back on."
			m.resend(now, "none")
		}
		m.checkHearing(ctx, now, s)
		return
	}
	var reporting, missing []store.Camera
	for _, c := range active(m.cameras) {
		if switched && s.Cameras[c.Key]["detect"] == "online" {
			reporting = append(reporting, c)
		} else {
			missing = append(missing, c)
		}
	}
	switch {
	case switched && len(missing) == 0:
		m.turnedOn(ctx, now, reporting, nil)
		return
	case switched:
		m.problem = "No picture yet from " + rooms(missing) + "."
	default:
		m.problem = onProblem(s)
	}
	switch {
	case now.Before(m.deadline):
	case switched:
		m.turnedOn(ctx, now, reporting, missing)
		return
	case m.by != 0 && !m.resumed:
		m.failedOn(ctx, now, s)
		return
	case !m.late:
		m.late = true
		m.event(now, "monitoring_late", m.problem)
		m.notify(notice("Monitoring isn't back on yet. " + m.problem + " The hub keeps trying."))
	}
	if !switched {
		m.resend(now, "none")
	}
}

func (m *monitoring) turnedOn(ctx context.Context, now time.Time, reporting, missing []store.Camera) {
	if err := m.st.ConfirmMonitoring(ctx, m.session, now, cameraIDs(reporting)); err != nil {
		slog.Error("recording the session's start failed", "err", err)
	}
	m.confirmed, m.problem, m.onAt = true, "", now
	m.eng.begin(ctx, now, m.session, cameraKeys(active(m.cameras)), cameraKeys(missing))
	var text string
	switch {
	case m.by != 0:
		text = "Monitoring is on. " + m.name(ctx, m.by) + " turned it on."
	case m.late || len(missing) > 0:
		text = "Monitoring is back on."
	}
	if len(missing) > 0 {
		text += " No picture from " + rooms(missing) + "."
	}
	if text != "" {
		m.notify(notice(text))
	}
}

// checkHearing tells both phones, once a session, of cameras that should
// hear but whose audio detection hasn't started by hearWithin after
// monitoring came on. Frigate 0.18.3 without the carried fix never starts it
// for a camera turned on after Frigate started. A camera without a picture
// was told already.
func (m *monitoring) checkHearing(ctx context.Context, now time.Time, s ingest.State) {
	if m.hearing || now.Sub(m.onAt) < hearWithin {
		return
	}
	m.hearing = true
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	cfg, err := m.fr.Config(ctx)
	if err != nil {
		return
	}
	var deaf []store.Camera
	for _, c := range active(m.cameras) {
		roles := s.Cameras[c.Key]
		if cfg.Cameras[c.Key].Listens() && roles["detect"] == "online" && roles["audio"] != "online" {
			deaf = append(deaf, c)
		}
	}
	if len(deaf) == 0 {
		return
	}
	text := "Monitoring is on, but the hub can't hear " + rooms(deaf) + ": Frigate hasn't started listening there."
	m.event(now, "audio_missing", text)
	m.notify(notice(text))
}

// failedOn ends a request Frigate never carried out, and makes sure the
// command doesn't take effect late.
func (m *monitoring) failedOn(ctx context.Context, now time.Time, s ingest.State) {
	if err := m.st.EndMonitoring(ctx, m.session, now, "failure"); err != nil {
		slog.Error("ending the session failed", "err", err)
	}
	why := frigateProblem(s)
	if why == "" {
		why = "Frigate didn't switch the cameras on."
	}
	m.notify(notice(m.name(ctx, m.by) + " turned monitoring on, but it didn't work. " + why + " Monitoring stays off."))
	m.session = 0
	m.switchTo(false, now, 0, now.Add(switchWithin))
}

// Monitoring is off once Frigate is in the "off" profile, no camera runs,
// and go2rtc holds no connection to any camera, such as a live view's. The
// hub keeps trying however long that takes. While Frigate is stopped no
// camera runs, so a check the hub started itself isn't late then; when the
// broker has lost Frigate or the hub, the hub can't tell.
func (m *monitoring) checkOff(ctx context.Context, now time.Time, s ingest.State) {
	up := s.Broker && s.Frigate == "online"
	var running []string
	for name, roles := range s.Cameras {
		if v := roles["detect"]; v == "online" || v == "offline" {
			running = append(running, name)
		}
	}
	slices.Sort(running)
	if m.confirmed {
		// Off is sent again at once whatever left it, but only a camera
		// that reported anything but disabled, or a connected stream, is
		// drift. Frigate 0.18.3 announces no profile as it starts, before
		// it applies its saved one: that alone is a plain event.
		kind, detail := "monitoring_drift", ""
		switch {
		case up && len(reporting(s)) > 0:
			detail = fmt.Sprintf("profile %q, %d cameras running", s.Profile, len(reporting(s)))
		case up && s.Profile != "" && s.Profile != "off":
			kind, detail = "profile_reapplied", fmt.Sprintf("Frigate announced profile %q with every camera off", s.Profile)
		case now.Sub(m.watchedAt) >= watchEvery:
			// Or something reads a camera's stream. A read Frigate doesn't
			// answer changes nothing: it may be stopped.
			m.watchedAt = now
			if connected, _ := m.streams(ctx); len(connected) > 0 {
				detail = fmt.Sprintf("%d streams connected", len(connected))
			}
		}
		if detail == "" {
			return
		}
		m.event(now, kind, detail)
		m.switchTo(false, now, 0, now.Add(switchWithin))
	}
	// After the hub or Frigate (re)connects, a running camera may not have
	// reported yet.
	heard := s.BrokerSince
	if s.FrigateSince.After(heard) {
		heard = s.FrigateSince
	}
	switch {
	case !up:
		m.problem = frigateProblem(s)
		if m.by == 0 && s.Broker && s.Frigate == "stopped" && m.deadline.Before(now.Add(switchWithin)) {
			m.deadline = now.Add(switchWithin)
		}
	case s.Profile != "off":
		m.problem = "Waiting for Frigate to switch the cameras off."
		m.resend(now, "off")
	case len(running) > 0:
		m.problem = m.roomsOf(running, func(c store.Camera) string { return c.Key }) + " didn't turn off."
	case now.Sub(heard) < hearWithin:
		m.problem = "Waiting to hear from every camera."
	default:
		connected, err := m.streams(ctx)
		switch {
		case err != nil:
			m.problem = "Frigate didn't say whether any camera is still connected."
		case len(connected) > 0:
			m.problem = "Something is still connected to " + m.roomsOf(connected, func(c store.Camera) string { return c.Stream }) + "."
		default:
			m.turnedOff(ctx, now)
			return
		}
	}
	if now.Before(m.deadline) || m.late {
		return
	}
	m.late = true
	m.event(now, "monitoring_late", m.problem)
	if m.by != 0 {
		m.notify(notice(m.name(ctx, m.by) + " turned monitoring off, but it isn't off yet. " + m.problem + " The hub keeps trying."))
	} else {
		m.notify(notice("Monitoring is off, but a camera may be on. " + m.problem + " The hub keeps trying."))
	}
}

// reporting names the cameras with any role that reports anything but
// disabled. Frigate's statuses aren't retained, and the hub forgets them
// when Frigate goes, so each was sent by the Frigate running now.
func reporting(s ingest.State) []string {
	var out []string
	for name, roles := range s.Cameras {
		for _, v := range roles {
			if v != "disabled" && v != "" {
				out = append(out, name)
				break
			}
		}
	}
	slices.Sort(out)
	return out
}

func (m *monitoring) turnedOff(ctx context.Context, now time.Time) {
	if m.session != 0 {
		if err := m.st.EndMonitoring(ctx, m.session, now, "user"); err != nil {
			slog.Error("ending the session failed", "err", err)
		}
		m.session = 0
	}
	m.confirmed, m.problem = true, ""
	switch {
	case m.late:
		m.notify(notice("Monitoring is off now."))
	case m.by != 0:
		m.notify(notice("Monitoring is off. " + m.name(ctx, m.by) + " turned it off."))
	}
}

// resend sends the profile again, if Frigate hasn't answered for a while.
// A command the broker didn't take is tried again the next second.
func (m *monitoring) resend(now time.Time, profile string) {
	if !m.sentAt.IsZero() && now.Sub(m.sentAt) < resendEvery {
		return
	}
	if m.fr.SetProfile(profile) == nil {
		m.sentAt = now
	}
}

// streams names the go2rtc streams holding a connection to a camera.
func (m *monitoring) streams(ctx context.Context) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	return m.fr.ConnectedStreams(ctx)
}

func (m *monitoring) refreshCameras(ctx context.Context) error {
	cams, err := m.st.Cameras(ctx)
	if err != nil {
		return err
	}
	m.cameras = cams
	return nil
}

// roomsOf names the cameras behind Frigate's names: a camera key or a stream.
func (m *monitoring) roomsOf(names []string, key func(store.Camera) string) string {
	var cams []store.Camera
	for _, n := range names {
		c := store.Camera{Room: n}
		for _, r := range m.cameras {
			if key(r) == n {
				c = r
			}
		}
		cams = append(cams, c)
	}
	return rooms(cams)
}

func (m *monitoring) name(ctx context.Context, user int64) string {
	u, _, err := m.st.UserByID(ctx, user)
	if err != nil {
		return "Someone"
	}
	return u.DisplayName
}

func (m *monitoring) event(now time.Time, kind, detail string) {
	if err := m.st.AddSystemEvent(context.Background(), now, kind, detail); err != nil {
		slog.Error("recording a system event failed", "err", err)
	}
}

func notice(text string) push.Message {
	return push.Message{Title: "dogwatch", Body: text, URL: "/", Topic: "monitoring"}
}

func frigateProblem(s ingest.State) string {
	switch {
	case !s.Broker:
		return "The hub can't reach the message broker."
	case s.Frigate == "stopped":
		return "Frigate isn't running."
	case s.Frigate != "online":
		return "The hub can't reach Frigate."
	}
	return ""
}

func onProblem(s ingest.State) string {
	if p := frigateProblem(s); p != "" {
		return p
	}
	return "Waiting for Frigate to switch the cameras on."
}

// offProblems says which cameras Frigate couldn't turn off again.
func offProblems(cfg *frigate.Config, cams []store.Camera) string {
	if _, ok := cfg.Profiles["off"]; !ok {
		return `Frigate has no "off" profile to turn the cameras off with.`
	}
	var missing, stayOn []store.Camera
	for _, c := range cams {
		fc, ok := cfg.Cameras[c.Key]
		switch {
		case !ok:
			missing = append(missing, c)
		case fc.Profiles["off"].Enabled == nil || *fc.Profiles["off"].Enabled:
			stayOn = append(stayOn, c)
		}
	}
	var p []string
	if len(missing) > 0 {
		p = append(p, "Frigate has no camera for "+rooms(missing)+".")
	}
	if len(stayOn) > 0 {
		p = append(p, `Frigate's "off" profile doesn't turn off `+rooms(stayOn)+".")
	}
	return strings.Join(p, " ")
}

func active(cams []store.Camera) []store.Camera {
	var out []store.Camera
	for _, c := range cams {
		if c.Status == "active" {
			out = append(out, c)
		}
	}
	return out
}

func cameraIDs(cams []store.Camera) []int64 {
	out := make([]int64, len(cams))
	for i, c := range cams {
		out[i] = c.ID
	}
	return out
}

func cameraKeys(cams []store.Camera) []string {
	var out []string
	for _, c := range cams {
		out = append(out, c.Key)
	}
	return out
}

// rooms lists the cameras' rooms for a sentence: "Hallway and Kitchen".
func rooms(cams []store.Camera) string {
	var names []string
	for _, c := range cams {
		names = append(names, c.Room)
	}
	switch len(names) {
	case 0:
		return ""
	case 1:
		return names[0]
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}
