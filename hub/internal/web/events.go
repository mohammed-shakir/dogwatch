package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"time"

	"dogwatch/hub/internal/store"
)

// eventDays is how far back the event list goes: as far as Frigate keeps
// recordings.
const eventDays = 3

// ClipStatus is where a sound episode's clip is.
type ClipStatus int

const (
	ClipWaiting   ClipStatus = iota // Frigate hasn't recorded all of it yet
	ClipPreparing                   // the hub is fetching it
	ClipReady                       // stored, ready to play
	ClipFailed                      // fetching failed; tried again shortly
	ClipNone                        // Frigate has no recording of it
	ClipRemoved                     // older than Frigate keeps recordings
)

// Media is the event pages' snapshots and clips, kept by the app.
type Media interface {
	// Clip says where the episode's clip is, and starts fetching it once
	// Frigate has recorded it.
	Clip(ctx context.Context, ep store.SoundEpisode) ClipStatus
	// ClipWindow is the stretch of recording the clip holds.
	ClipWindow(ep store.SoundEpisode) (from, to time.Time)
	// OpenClip and OpenSnapshot open a stored file; an error wrapping
	// os.ErrNotExist when there is none.
	OpenClip(ep store.SoundEpisode) (*os.File, error)
	OpenSnapshot(ep store.SoundEpisode) (*os.File, error)
	HasSnapshot(ep store.SoundEpisode) bool
}

// EventRow is a sound episode in the event list.
type EventRow struct {
	ID       int64
	Kind     string
	Room     string
	Start    time.Time
	Duration string
	Alert    string
}

// EventView is one sound episode's page.
type EventView struct {
	store.SoundEpisode
	Duration   string
	AlertState string
	Snapshot   bool
	Clip       ClipStatus
	ClipFrom   time.Time
	ClipTo     time.Time
}

// MuteView is how a person has muted bark alerts; nil when not.
type MuteView struct {
	Forever bool
	Until   time.Time
}

func (s *server) muteView(ctx context.Context, userID int64) (*MuteView, error) {
	m, err := s.st.BarkMute(ctx, userID)
	if err != nil || !m.Active(s.now()) {
		return nil, err
	}
	return &MuteView{Forever: m.Forever, Until: m.Until}, nil
}

func (s *server) events(w http.ResponseWriter, r *http.Request, a auth) {
	eps, err := s.st.SoundEpisodes(r.Context(), s.now().AddDate(0, 0, -eventDays))
	if err != nil {
		s.fail(w, err)
		return
	}
	p := page{Title: "Events", Nav: "events", User: &a.user}
	for _, ep := range eps {
		p.Events = append(p.Events, EventRow{ID: ep.ID, Kind: ep.Kind, Room: ep.Room, Start: ep.Start,
			Duration: episodeDuration(ep), Alert: alertState(ep.Alert)})
	}
	s.render(w, http.StatusOK, "events", p)
}

// The clip and snapshot are what may still change, so the page refreshes
// until they are settled. The snapshot is taken as the episode starts; one
// that isn't there a minute later isn't coming.
const (
	eventRefresh = 10
	snapshotWait = time.Minute
)

func (s *server) soundEvent(w http.ResponseWriter, r *http.Request, a auth) {
	ep, ok := s.episode(w, r)
	if !ok {
		return
	}
	v := EventView{SoundEpisode: ep, Duration: episodeDuration(ep), AlertState: alertState(ep.Alert), Clip: ClipNone}
	if s.media != nil {
		v.Snapshot = s.media.HasSnapshot(ep)
		v.Clip = s.media.Clip(r.Context(), ep)
		v.ClipFrom, v.ClipTo = s.media.ClipWindow(ep)
	}
	p := page{Title: "Event", Nav: "events", User: &a.user, Event: &v}
	var err error
	if p.Mute, err = s.muteView(r.Context(), a.user.ID); err != nil {
		s.fail(w, err)
		return
	}
	clipComing := v.Clip == ClipWaiting || v.Clip == ClipPreparing || v.Clip == ClipFailed
	snapshotComing := s.media != nil && !v.Snapshot && v.Clip != ClipReady && s.now().Sub(ep.Start) < snapshotWait
	if clipComing || snapshotComing {
		p.Refresh = eventRefresh
	}
	s.render(w, http.StatusOK, "event", p)
}

// episode loads the sound episode the path names, or answers 404.
func (s *server) episode(w http.ResponseWriter, r *http.Request) (store.SoundEpisode, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		http.NotFound(w, r)
		return store.SoundEpisode{}, false
	}
	ep, err := s.st.SoundEpisodeByID(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return store.SoundEpisode{}, false
	}
	if err != nil {
		s.fail(w, err)
		return store.SoundEpisode{}, false
	}
	return ep, true
}

func (s *server) snapshot(w http.ResponseWriter, r *http.Request, _ auth) {
	s.serveMedia(w, r, "image/jpeg", func(ep store.SoundEpisode) (*os.File, error) { return s.media.OpenSnapshot(ep) })
}

func (s *server) clip(w http.ResponseWriter, r *http.Request, _ auth) {
	s.serveMedia(w, r, "video/mp4", func(ep store.SoundEpisode) (*os.File, error) { return s.media.OpenClip(ep) })
}

// serveMedia serves a stored file with ranges, which Safari needs to play a
// video. It isn't kept in the phone's cache.
func (s *server) serveMedia(w http.ResponseWriter, r *http.Request, contentType string, open func(store.SoundEpisode) (*os.File, error)) {
	if s.media == nil {
		http.NotFound(w, r)
		return
	}
	ep, ok := s.episode(w, r)
	if !ok {
		return
	}
	f, err := open(ep)
	if errors.Is(err, os.ErrNotExist) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		s.fail(w, err)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "no-store")
	http.ServeContent(w, r, "", fi.ModTime(), f)
}

// openAlert is where a push leads: it records that this person opened it,
// and goes on to the alert's event once the engine has started it, which
// takes seconds. An alert still without one after alertWait never gets one.
const alertWait = 30 * time.Second

func (s *server) openAlert(w http.ResponseWriter, r *http.Request, a auth) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		http.NotFound(w, r)
		return
	}
	opened, err := s.st.OpenAlert(r.Context(), s.now(), a.user.ID, id)
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	if opened.Episode != 0 {
		http.Redirect(w, r, fmt.Sprintf("/events/sound/%d", opened.Episode), http.StatusSeeOther)
		return
	}
	p := page{Title: "Alert", Nav: "events", User: &a.user, Alert: &opened}
	if s.now().Sub(opened.TriggeredAt) < alertWait {
		p.Refresh = 2
	}
	s.render(w, http.StatusOK, "alert", p)
}

// received records that a push arrived on a phone, on the hub's clock. The
// service worker asks; nothing waits for the answer.
func (s *server) received(w http.ResponseWriter, r *http.Request) {
	a, ok := s.current(w, r)
	if !ok {
		http.Error(w, "Log in first.", http.StatusUnauthorized)
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		http.NotFound(w, r)
		return
	}
	err = s.st.DeliveryReceived(r.Context(), s.now(), a.user.ID, id)
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// The mutes a person can choose.
var muteFor = map[string]time.Duration{"1h": time.Hour, "8h": 8 * time.Hour}

func (s *server) setMute(w http.ResponseWriter, r *http.Request, a auth) {
	r.Body = http.MaxBytesReader(w, r.Body, maxForm)
	if s.mute(w, r, a, r.PostFormValue("for")) {
		http.Redirect(w, r, "/settings#alerts", http.StatusSeeOther)
	}
}

// muteFromEvent mutes for an hour and goes back to the event.
func (s *server) muteFromEvent(w http.ResponseWriter, r *http.Request, a auth) {
	ep, ok := s.episode(w, r)
	if ok && s.mute(w, r, a, "1h") {
		http.Redirect(w, r, fmt.Sprintf("/events/sound/%d", ep.ID), http.StatusSeeOther)
	}
}

// mute sets a person's bark alerts: on, muted for a while, or muted until
// they turn them back on.
func (s *server) mute(w http.ResponseWriter, r *http.Request, a auth, choice string) bool {
	now := s.now()
	var m store.Mute
	switch choice {
	case "on":
	case "forever":
		m.Forever = true
	default:
		d, ok := muteFor[choice]
		if !ok {
			http.Error(w, "Bad request.", http.StatusBadRequest)
			return false
		}
		m.Until = now.Add(d)
	}
	if err := s.st.SetBarkMute(r.Context(), now, a.user.ID, m); err != nil {
		s.fail(w, err)
		return false
	}
	return true
}

// episodeDuration is how long the sound went on: each detection covers
// about a second.
func episodeDuration(ep store.SoundEpisode) string {
	if ep.End.IsZero() {
		return "going on"
	}
	d := ep.End.Sub(ep.Start).Round(time.Second) + time.Second
	if d < time.Minute {
		return fmt.Sprintf("%d s", int(d.Seconds()))
	}
	return fmt.Sprintf("%d min %d s", int(d.Minutes()), int(d.Seconds())%60)
}

// alertState sums up an alert's pushes; empty when there is no alert.
func alertState(a *store.Alert) string {
	if a == nil {
		return ""
	}
	n := map[string]int{}
	for _, d := range a.Deliveries {
		n[d.Status]++
	}
	switch {
	case n["sent"] > 0:
		return "Pushed"
	case n["queued"] > 0:
		return "Sending"
	case n["cooldown"] > 0:
		return "Cooldown"
	case n["muted"] > 0 && n["muted"] == len(a.Deliveries):
		return "Muted"
	case len(a.Deliveries) == 0:
		return "No phone had notifications on"
	}
	return "Not delivered"
}
