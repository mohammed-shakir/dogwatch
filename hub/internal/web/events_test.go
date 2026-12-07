package web

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"dogwatch/hub/internal/store"
)

// fakeMedia serves files from a directory, with the clip status set.
type fakeMedia struct {
	dir    string
	status ClipStatus
}

func (f *fakeMedia) Clip(context.Context, store.SoundEpisode) ClipStatus { return f.status }
func (f *fakeMedia) ClipWindow(ep store.SoundEpisode) (time.Time, time.Time) {
	return ep.Start.Add(-5 * time.Second), ep.End.Add(5 * time.Second)
}
func (f *fakeMedia) OpenClip(store.SoundEpisode) (*os.File, error) {
	return os.Open(filepath.Join(f.dir, "clip"))
}
func (f *fakeMedia) OpenSnapshot(store.SoundEpisode) (*os.File, error) {
	return os.Open(filepath.Join(f.dir, "snap"))
}
func (f *fakeMedia) HasSnapshot(store.SoundEpisode) bool {
	_, err := os.Stat(filepath.Join(f.dir, "snap"))
	return err == nil
}

const pw = "correct horse battery"

// eventHarness is alice and bob, each logged in on a phone with
// notifications on; a camera; a bark an hour ago, with an alert pushed to
// both phones; and a whine without one.
type eventHarness struct {
	*harness
	media      *fakeMedia
	alice, bob int64
	aliceC     *http.Client
	bobC       *http.Client
	alert      store.AddedAlert
	start      time.Time
}

func newEventHarness(t *testing.T) *eventHarness {
	t.Helper()
	m := &fakeMedia{dir: t.TempDir(), status: ClipReady}
	os.WriteFile(filepath.Join(m.dir, "clip"), []byte("0123456789"), 0o600)
	os.WriteFile(filepath.Join(m.dir, "snap"), []byte("jpeg"), 0o600)
	h := &eventHarness{harness: newHarnessWith(t, Config{Password: cheap, Media: m}), media: m}
	ctx := context.Background()
	h.alice, h.bob = h.addUser("alice", pw), h.addUser("bob", pw)
	h.aliceC, h.bobC = h.browser(), h.browser()
	h.mustLogin(h.aliceC, "alice", pw, "Alice's phone")
	h.mustLogin(h.bobC, "bob", pw, "Bob's phone")
	h.pointAt(h.alice, "Alice's phone", "https://push.example/alice")
	h.pointAt(h.bob, "Bob's phone", "https://push.example/bob")
	if _, err := h.st.AddCamera(ctx, h.clock.now(), store.Camera{Key: "cam1", Name: "Cam", Room: "Kitchen", Stream: "cam1", Status: "active"}); err != nil {
		t.Fatal(err)
	}
	h.start = h.clock.now().Add(-time.Hour)
	err := h.st.WriteActivity(ctx, []store.ActivityChange{
		{Kind: store.EpisodeOpened, Ref: 1, At: h.start, Camera: "cam1", Sound: "bark", Detections: 1},
		{Kind: store.EpisodeClosed, Ref: 1, At: h.start.Add(11 * time.Second), Detections: 9},
		{Kind: store.EpisodeOpened, Ref: 2, At: h.start.Add(time.Minute), Camera: "cam1", Sound: "whine", Detections: 1},
	}, map[int64]int64{})
	if err != nil {
		t.Fatal(err)
	}
	if h.alert, err = h.st.AddAlert(ctx, store.NewAlert{Kind: "bark", Camera: "cam1", Rule: "bark", Label: "Barking in Kitchen",
		TriggeredAt: h.start.Add(2 * time.Second), RunStart: h.start, DecidedAt: h.start.Add(2 * time.Second)}); err != nil {
		t.Fatal(err)
	}
	for _, d := range h.alert.Queued {
		h.st.DeliveryResult(ctx, d.ID, h.start.Add(3*time.Second), "sent", 201)
	}
	return h
}

func TestEventPages(t *testing.T) {
	h := newEventHarness(t)
	r := h.do(h.aliceC, "GET", "/events", nil)
	expect(t, "events", r, 200, "Barking", "Whining", "Kitchen", "12 s", "going on", `href="/events/sound/1"`, "Pushed")

	r = h.do(h.aliceC, "GET", "/events/sound/1", nil)
	expect(t, "bark", r, 200, "Barking", "Kitchen", "9 detections",
		`src="/media/sound/1/snapshot.jpg"`, `<video class="clip" src="/media/sound/1/clip.mp4"`, "playsinline",
		"Pushed", "Barking in Kitchen", "Name of alice", "Alice&#39;s phone", "Name of bob", "Mute my bark alerts for 1 hour")
	if strings.Contains(r.body, `http-equiv="refresh"`) {
		t.Error("a settled page refreshes")
	}
	if csp := r.header.Get("Content-Security-Policy"); !strings.Contains(csp, "media-src 'self'") {
		t.Errorf("CSP %q", csp)
	}
	// A whine has no alert and no mute button.
	r = h.do(h.bobC, "GET", "/events/sound/2", nil)
	expect(t, "whine", r, 200, "Whining")
	if strings.Contains(r.body, "Mute") || strings.Contains(r.body, "<h2>Alert</h2>") {
		t.Error("the whine offers an alert or a mute")
	}
	for _, path := range []string{"/events/sound/99", "/events/sound/0", "/events/sound/-1", "/events/sound/x", "/events/sound/1x"} {
		if r := h.do(h.aliceC, "GET", path, nil); r.code != 404 {
			t.Errorf("GET %s: %d", path, r.code)
		}
	}
}

// While the clip is on its way, the page says so and refreshes itself.
func TestEventPageWhileTheClipComes(t *testing.T) {
	h := newEventHarness(t)
	for status, text := range map[ClipStatus]string{
		ClipWaiting:   "Frigate is still recording it",
		ClipPreparing: "Getting the clip from Frigate",
		ClipFailed:    "tries again in a minute",
	} {
		h.media.status = status
		r := h.do(h.aliceC, "GET", "/events/sound/1", nil)
		expect(t, text, r, 200, text, `<meta http-equiv="refresh" content="10" />`)
	}
	for status, text := range map[ClipStatus]string{ClipNone: "Frigate has no recording of it", ClipRemoved: "kept for 3 days"} {
		h.media.status = status
		r := h.do(h.aliceC, "GET", "/events/sound/1", nil)
		expect(t, text, r, 200, text)
		if strings.Contains(r.body, "refresh") || strings.Contains(r.body, "<video") {
			t.Errorf("%s: refreshes or shows a video", text)
		}
	}
}

// The page waits for a missing snapshot only in the episode's first minute,
// and never while it shows the clip.
func TestEventPageWithoutSnapshot(t *testing.T) {
	h := newEventHarness(t)
	os.Remove(filepath.Join(h.media.dir, "snap"))
	h.media.status = ClipNone
	r := h.do(h.aliceC, "GET", "/events/sound/1", nil)
	expect(t, "an hour old", r, 200, "No snapshot.")
	if strings.Contains(r.body, "refresh") {
		t.Error("an hour-old episode waits for its snapshot")
	}
	if err := h.st.WriteActivity(context.Background(), []store.ActivityChange{
		{Kind: store.EpisodeOpened, Ref: 3, At: h.clock.now().Add(-20 * time.Second), Camera: "cam1", Sound: "bark", Detections: 1},
	}, map[int64]int64{}); err != nil {
		t.Fatal(err)
	}
	r = h.do(h.aliceC, "GET", "/events/sound/3", nil)
	expect(t, "20 s old", r, 200, "No snapshot.", `<meta http-equiv="refresh" content="10" />`)
	h.media.status = ClipReady
	r = h.do(h.aliceC, "GET", "/events/sound/3", nil)
	expect(t, "20 s old, clip ready", r, 200, "<video")
	if strings.Contains(r.body, "refresh") {
		t.Error("the page refreshes under a playing clip")
	}
}

// Media is served whole or in ranges, kept out of the phone's cache, and
// only with a session.
func TestMediaServing(t *testing.T) {
	h := newEventHarness(t)
	r := h.do(h.aliceC, "GET", "/media/sound/1/clip.mp4", nil, "Range", "bytes=2-5")
	if r.code != 206 || r.body != "2345" || r.header.Get("Content-Type") != "video/mp4" ||
		r.header.Get("Content-Range") != "bytes 2-5/10" || r.header.Get("Cache-Control") != "no-store" {
		t.Errorf("range: %d %q %v", r.code, r.body, r.header)
	}
	r = h.do(h.aliceC, "GET", "/media/sound/1/clip.mp4", nil)
	if r.code != 200 || r.body != "0123456789" || r.header.Get("Accept-Ranges") != "bytes" {
		t.Errorf("whole: %d %q %v", r.code, r.body, r.header)
	}
	r = h.do(h.bobC, "GET", "/media/sound/1/snapshot.jpg", nil)
	if r.code != 200 || r.body != "jpeg" || r.header.Get("Content-Type") != "image/jpeg" {
		t.Errorf("snapshot: %d %q", r.code, r.body)
	}
	if r := h.do(h.aliceC, "GET", "/media/sound/99/clip.mp4", nil); r.code != 404 {
		t.Errorf("unknown episode: %d", r.code)
	}
	os.Remove(filepath.Join(h.media.dir, "clip"))
	if r := h.do(h.aliceC, "GET", "/media/sound/1/clip.mp4", nil); r.code != 404 {
		t.Errorf("no clip: %d", r.code)
	}
	if r := h.do(h.browser(), "GET", "/media/sound/1/snapshot.jpg", nil); r.code != 303 {
		t.Errorf("without a session: %d", r.code)
	}
}

// A push leads to its alert: opening it records the opener's deliveries
// only, then goes on to the event.
func TestOpenAlert(t *testing.T) {
	h := newEventHarness(t)
	r := h.do(h.aliceC, "GET", fmt.Sprintf("/alerts/%d", h.alert.ID), nil)
	if r.code != 303 || r.header.Get("Location") != "/events/sound/1" {
		t.Errorf("open: %d %s", r.code, r.header.Get("Location"))
	}
	if n := h.count("SELECT count(*) FROM alert_delivery WHERE opened_at IS NOT NULL AND user_id = ?", h.alice); n != 1 {
		t.Errorf("alice's opened: %d", n)
	}
	if n := h.count("SELECT count(*) FROM alert_delivery WHERE opened_at IS NOT NULL AND user_id = ?", h.bob); n != 0 {
		t.Errorf("bob's opened: %d", n)
	}
	if r := h.do(h.aliceC, "GET", "/alerts/999", nil); r.code != 404 {
		t.Errorf("unknown alert: %d", r.code)
	}
	// An alert whose episode the engine hasn't started yet waits for it.
	a, err := h.st.AddAlert(context.Background(), store.NewAlert{Kind: "bark", Camera: "cam1", Rule: "bark", Label: "Barking in Kitchen",
		TriggeredAt: h.clock.now(), RunStart: h.clock.now().Add(-2 * time.Second), DecidedAt: h.clock.now(), Cooldown: true})
	if err != nil {
		t.Fatal(err)
	}
	r = h.do(h.aliceC, "GET", fmt.Sprintf("/alerts/%d", a.ID), nil)
	expect(t, "unlinked alert", r, 200, `<meta http-equiv="refresh" content="2" />`, "Opening the event")
	// One that never gets its episode stops waiting and says so.
	h.clock.add(30 * time.Second)
	r = h.do(h.aliceC, "GET", fmt.Sprintf("/alerts/%d", a.ID), nil)
	expect(t, "alert without an event", r, 200, "Barking in Kitchen", "no sound event", `href="/events"`)
	if strings.Contains(r.body, "refresh") {
		t.Error("an alert without an event refreshes")
	}
}

// A phone reports a push arrived, on the hub's clock; only for its own
// person, with a session, from the app itself.
func TestDeliveryReceived(t *testing.T) {
	h := newEventHarness(t)
	alices, bobs := h.alert.Queued[0].ID, h.alert.Queued[1].ID
	h.clock.add(90 * time.Second)
	r := h.do(h.aliceC, "POST", fmt.Sprintf("/deliveries/%d/received", alices), nil)
	if r.code != 204 {
		t.Errorf("own: %d %s", r.code, r.body)
	}
	if n := h.count("SELECT count(*) FROM alert_delivery WHERE id = ? AND received_at = ?", alices, h.clock.now().UnixMilli()); n != 1 {
		t.Error("received_at isn't the hub's time")
	}
	if r := h.do(h.aliceC, "POST", fmt.Sprintf("/deliveries/%d/received", bobs), nil); r.code != 404 {
		t.Errorf("bob's, by alice: %d", r.code)
	}
	if r := h.do(h.browser(), "POST", fmt.Sprintf("/deliveries/%d/received", bobs), nil); r.code != 401 {
		t.Errorf("without a session: %d", r.code)
	}
	if r := h.do(h.bobC, "POST", fmt.Sprintf("/deliveries/%d/received", bobs), nil, "Sec-Fetch-Site", "cross-site"); r.code != 403 {
		t.Errorf("from another site: %d", r.code)
	}
	if n := h.count("SELECT count(*) FROM alert_delivery WHERE received_at IS NOT NULL"); n != 1 {
		t.Errorf("%d received", n)
	}
	if r := h.do(h.aliceC, "GET", fmt.Sprintf("/deliveries/%d/received", alices), nil); r.code != 405 {
		t.Errorf("GET: %d", r.code)
	}
}

// Each person mutes their own bark alerts; while muted, their Live page and
// Settings say so, and until when.
func TestMuteBarkAlerts(t *testing.T) {
	h := newEventHarness(t)
	r := h.do(h.aliceC, "GET", "/settings", nil)
	expect(t, "settings", r, 200, "Bark alerts are on for you", "Mute for 1 hour", "Mute for 8 hours", "Mute until I turn them back on")

	r = h.do(h.aliceC, "POST", "/settings/mute", url.Values{"for": {"8h"}})
	if r.code != 303 || r.header.Get("Location") != "/settings#alerts" {
		t.Errorf("mute: %d %s", r.code, r.header.Get("Location"))
	}
	until := h.clock.now().Add(8 * time.Hour).Local()
	note := "Your bark alerts are muted until " + until.Format("Mon 2 Jan") + ", " + until.Format("15:04")
	expect(t, "settings, muted", h.do(h.aliceC, "GET", "/settings", nil), 200, note, "Turn bark alerts back on")
	expect(t, "live, muted", h.do(h.aliceC, "GET", "/", nil), 200, note)
	expect(t, "event, muted", h.do(h.aliceC, "GET", "/events/sound/1", nil), 200, note)
	if r := h.do(h.bobC, "GET", "/", nil); strings.Contains(r.body, "muted") {
		t.Error("bob's Live page says muted")
	}

	h.do(h.aliceC, "POST", "/settings/mute", url.Values{"for": {"forever"}})
	expect(t, "forever", h.do(h.aliceC, "GET", "/", nil), 200, "muted until you turn them back on")
	h.do(h.aliceC, "POST", "/settings/mute", url.Values{"for": {"on"}})
	if r := h.do(h.aliceC, "GET", "/", nil); strings.Contains(r.body, "muted") {
		t.Error("still muted after turning back on")
	}
	if r := h.do(h.aliceC, "POST", "/settings/mute", url.Values{"for": {"2h"}}); r.code != 400 {
		t.Errorf("an unknown choice: %d", r.code)
	}

	// From the event page: an hour, back to the event.
	r = h.do(h.bobC, "POST", "/events/sound/1/mute", url.Values{})
	if r.code != 303 || r.header.Get("Location") != "/events/sound/1" {
		t.Errorf("mute from the event: %d %s", r.code, r.header.Get("Location"))
	}
	m, _ := h.st.BarkMute(context.Background(), h.bob)
	if !m.Until.Equal(h.clock.now().Add(time.Hour)) {
		t.Errorf("bob's mute %+v", m)
	}
	// Once the hour is over, nothing says muted.
	h.clock.add(time.Hour)
	if r := h.do(h.bobC, "GET", "/", nil); strings.Contains(r.body, "muted") {
		t.Error("an expired mute shows")
	}
	if r := h.do(h.bobC, "POST", "/events/sound/99/mute", url.Values{}); r.code != 404 {
		t.Errorf("unknown event: %d", r.code)
	}
}

// After logging in, a person lands on the page they asked for, if it is on
// this site.
func TestLoginReturnsToThePage(t *testing.T) {
	h := newHarness(t, cheap)
	h.addUser("alice", pw)
	c := h.browser()
	r := h.do(c, "GET", "/alerts/7", nil)
	if r.header.Get("Location") != "/login?next=%2Falerts%2F7" {
		t.Fatalf("redirect %q", r.header.Get("Location"))
	}
	expect(t, "login page", h.do(c, "GET", "/login?next=%2Falerts%2F7", nil), 200, `name="next" value="/alerts/7"`)
	r = h.do(c, "POST", "/login", url.Values{"username": {"alice"}, "password": {pw}, "device": {"Phone"}, "next": {"/alerts/7"}})
	if r.code != 303 || r.header.Get("Location") != "/alerts/7" {
		t.Errorf("after login: %d %s", r.code, r.header.Get("Location"))
	}
	if r := h.do(c, "GET", "/login?next=%2Fevents", nil); r.header.Get("Location") != "/events" {
		t.Errorf("logged in already: %s", r.header.Get("Location"))
	}
	for _, next := range []string{"//evil.example/x", "https://evil.example/", "/\\evil.example", "javascript:alert(1)",
		"/a\r\nSet-Cookie: x", "evil", "", "/ /x", "\\\\evil.example"} {
		if got := localPath(next); got != "/" {
			t.Errorf("localPath(%q) = %q", next, got)
		}
	}
	for _, ok := range []string{"/", "/events/sound/3", "/alerts/7", "/settings#alerts", "/events?x=1"} {
		if got := localPath(ok); got != ok {
			t.Errorf("localPath(%q) = %q", ok, got)
		}
	}
}
