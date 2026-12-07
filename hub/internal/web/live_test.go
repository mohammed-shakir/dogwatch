package web

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
)

type fakeLive struct {
	view      LiveView
	ch        chan LiveView
	cancelled chan struct{}
}

func newFakeLive(v LiveView) *fakeLive {
	return &fakeLive{view: v, ch: make(chan LiveView, 1), cancelled: make(chan struct{})}
}

func (f *fakeLive) Live() LiveView { return f.view }

func (f *fakeLive) Subscribe() (<-chan LiveView, func()) {
	return f.ch, func() { close(f.cancelled) }
}

var since = time.Date(2000, 1, 3, 11, 5, 0, 0, time.UTC)

func TestLivePage(t *testing.T) {
	for _, c := range []struct {
		view LiveView
		want []string
	}{
		{LiveView{}, []string{"Checking monitoring…"}},
		{LiveView{Monitoring: "off"}, []string{"Monitoring is off.", `name="to" value="on"`, "Turn monitoring on"}},
		{LiveView{Monitoring: "turning_on", Problem: "Waiting for Frigate to switch the cameras on."},
			[]string{"Turning on…", "Waiting for Frigate", `name="to" value="off"`}},
		{LiveView{Monitoring: "turning_off"}, []string{"Turning off…"}},
		{LiveView{Monitoring: "on"}, []string{"Watching"}},
		{LiveView{Monitoring: "on", State: "not_visible", Since: since}, []string{"Not visible", "since " + since.Local().Format("15:04")}},
		{LiveView{Monitoring: "on", State: "resting", Room: "Living room", Since: since,
			Sounds: []LiveSound{{Sound: "whine", Room: "Hallway", Since: since}}},
			[]string{"Resting", "Living room · since", "Whining", "Hallway · since"}},
		{LiveView{Monitoring: "on", State: "no_data", Since: since, Down: []string{"Hallway", "Kitchen"}},
			[]string{"No data", "Not working", "Hallway, Kitchen"}},
		{LiveView{Monitoring: "on", Cameras: []LiveCamera{{ID: 1, Name: "Hallway camera"}, {ID: 2, Name: "Kitchen camera"}}},
			[]string{"Watching", `data-monitoring="on"`, `data-camera="1"`, "Hallway camera", `data-camera="2"`, "Kitchen camera",
				`<video class="clip" playsinline hidden>`, `src="/static/live.`}},
	} {
		h := newHarnessWith(t, Config{Password: cheap, Live: newFakeLive(c.view)})
		h.addUser("alice", "correct horse battery")
		b := h.browser()
		h.mustLogin(b, "alice", "correct horse battery", "Phone")
		expect(t, c.want[0], h.do(b, "GET", "/", nil), 200, c.want...)
	}
}

// A camera can be picked only while the hub offers it: while monitoring is on.
func TestNoCamerasUnlessOffered(t *testing.T) {
	for _, v := range []LiveView{{Monitoring: "on"}, {Monitoring: "turning_off"}, {Monitoring: "off"}} {
		h := newHarnessWith(t, Config{Password: cheap, Live: newFakeLive(v)})
		h.addUser("alice", "correct horse battery")
		b := h.browser()
		h.mustLogin(b, "alice", "correct horse battery", "Phone")
		r := h.do(b, "GET", "/", nil)
		if strings.Contains(r.body, "data-camera") || !strings.Contains(r.body, `data-monitoring="`+v.Monitoring+`"`) {
			t.Errorf("%s: %s", v.Monitoring, r.body)
		}
	}
}

// No button while monitoring turns off: there is nothing to switch.
func TestNoButtonWhileTurningOff(t *testing.T) {
	h := newHarnessWith(t, Config{Password: cheap, Live: newFakeLive(LiveView{Monitoring: "turning_off"})})
	h.addUser("alice", "correct horse battery")
	b := h.browser()
	h.mustLogin(b, "alice", "correct horse battery", "Phone")
	if r := h.do(b, "GET", "/", nil); strings.Contains(r.body, `action="/monitoring"`) {
		t.Error("a switch while turning off")
	}
}

func TestSwitchMonitoring(t *testing.T) {
	type call struct {
		user int64
		on   bool
	}
	var calls []call
	toggle := func(_ context.Context, user int64, on bool) error {
		calls = append(calls, call{user, on})
		if !on {
			return errors.New("Monitoring is already off.")
		}
		return nil
	}
	h := newHarnessWith(t, Config{Password: cheap, Live: newFakeLive(LiveView{Monitoring: "off"}), Toggle: toggle})
	alice := h.addUser("alice", "correct horse battery")
	b := h.browser()
	h.mustLogin(b, "alice", "correct horse battery", "Phone")

	if r := h.do(b, "POST", "/monitoring", url.Values{"to": {"on"}}); r.code != http.StatusSeeOther || r.header.Get("Location") != "/" {
		t.Errorf("on: %d %s", r.code, r.header.Get("Location"))
	}
	expect(t, "a refused switch", h.do(b, "POST", "/monitoring", url.Values{"to": {"off"}}), http.StatusConflict,
		"Monitoring is already off.", "Monitoring is off.")
	expect(t, "no direction", h.do(b, "POST", "/monitoring", url.Values{"to": {"maybe"}}), http.StatusBadRequest)
	if want := []call{{alice, true}, {alice, false}}; !slices.Equal(calls, want) {
		t.Errorf("calls %v, want %v", calls, want)
	}
	if r := h.do(b, "POST", "/monitoring", url.Values{"to": {"on"}}, "Sec-Fetch-Site", "cross-site"); r.code != http.StatusForbidden || len(calls) != 2 {
		t.Errorf("cross-site switch: %d, %d calls", r.code, len(calls))
	}

	// Without a switch, nothing can be switched.
	h = newHarnessWith(t, Config{Password: cheap})
	h.addUser("alice", "correct horse battery")
	b = h.browser()
	h.mustLogin(b, "alice", "correct horse battery", "Phone")
	expect(t, "no switch", h.do(b, "POST", "/monitoring", url.Values{"to": {"on"}}), http.StatusConflict, "be switched here")
}

// stream opens the updates stream as the browser.
func (h *harness) stream(c *http.Client) (*http.Response, *bufio.Reader) {
	h.t.Helper()
	res, err := c.Get(h.srv.URL + "/updates")
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { res.Body.Close() })
	return res, bufio.NewReader(res.Body)
}

// next reads the next event, comments included, up to its blank line.
func next(t *testing.T, r *bufio.Reader) string {
	t.Helper()
	var lines []string
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return strings.Join(append(lines, "EOF"), "\n")
		}
		if line == "\n" {
			return strings.Join(lines, "\n")
		}
		lines = append(lines, strings.TrimSuffix(line, "\n"))
	}
}

// swapped decodes a swap event.
func swapped(t *testing.T, event string) (id, html string) {
	t.Helper()
	data, ok := strings.CutPrefix(event, "event: swap\ndata: ")
	var m struct{ ID, HTML string }
	if !ok || json.Unmarshal([]byte(data), &m) != nil {
		t.Fatalf("not a swap: %q", event)
	}
	return m.ID, m.HTML
}

func TestUpdates(t *testing.T) {
	prev := keepAlive
	keepAlive = 50 * time.Millisecond
	t.Cleanup(func() { keepAlive = prev })
	live := newFakeLive(LiveView{Monitoring: "on", State: "active", Room: "Living room", Since: since})
	h := newHarnessWith(t, Config{Password: cheap, Live: live})
	h.addUser("alice", "correct horse battery")

	// Logged out, there is nothing to stream.
	if res, _ := h.stream(h.browser()); res.StatusCode != http.StatusSeeOther {
		t.Errorf("logged out: %d", res.StatusCode)
	}

	b := h.browser()
	h.mustLogin(b, "alice", "correct horse battery", "Phone")
	res, r := h.stream(b)
	if res.StatusCode != 200 || res.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatalf("stream: %d %q", res.StatusCode, res.Header.Get("Content-Type"))
	}
	// The first event is the view as it is now.
	if id, html := swapped(t, next(t, r)); id != "live" || !strings.HasPrefix(html, `<section id="live"`) ||
		!strings.Contains(html, "Active") || !strings.Contains(html, "Living room") {
		t.Errorf("first event: %s %q", id, html)
	}
	live.ch <- LiveView{Monitoring: "on", State: "resting", Room: "Hallway", Since: since}
	for {
		ev := next(t, r)
		if ev == ": keep-alive" {
			continue
		}
		if _, html := swapped(t, ev); !strings.Contains(html, "Resting") || !strings.Contains(html, "Hallway") {
			t.Errorf("update: %q", html)
		}
		break
	}

	// Once the session ends, the next keep-alive ends the stream.
	if r := h.do(b, "POST", "/logout", url.Values{}); r.code != http.StatusSeeOther {
		t.Fatalf("logout: %d", r.code)
	}
	for n := 0; ; n++ {
		ev := next(t, r)
		if ev == "EOF" {
			break
		}
		if ev != ": keep-alive" || n == 5 {
			t.Fatalf("after logout: %q, after %d keep-alives", ev, n)
		}
	}
	select {
	case <-live.cancelled:
	case <-time.After(5 * time.Second):
		t.Error("the stream ended without cancelling its subscription")
	}
}

func TestUpdatesEnd(t *testing.T) {
	live := newFakeLive(LiveView{Monitoring: "off"})
	h := newHarnessWith(t, Config{Password: cheap, Live: live})
	h.addUser("alice", "correct horse battery")
	b := h.browser()
	h.mustLogin(b, "alice", "correct horse battery", "Phone")
	_, r := h.stream(b)
	if _, html := swapped(t, next(t, r)); !strings.Contains(html, "Monitoring is off.") {
		t.Errorf("first event: %q", html)
	}
	// The hub shutting down closes the channel, which ends the stream.
	close(live.ch)
	if ev := next(t, r); ev != "EOF" {
		t.Errorf("after the channel closed: %q", ev)
	}

	// Without a Live view, the stream says not to reconnect.
	h = newHarness(t, cheap)
	h.addUser("alice", "correct horse battery")
	b = h.browser()
	h.mustLogin(b, "alice", "correct horse battery", "Phone")
	if res, _ := h.stream(b); res.StatusCode != http.StatusNoContent {
		t.Errorf("without a Live view: %d", res.StatusCode)
	}
}
