package web

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"testing"
	"time"
)

// fakeStreams plays what the test writes, and records what was closed.
type fakeStreams struct {
	mu       sync.Mutex
	refuse   error
	opened   []string // user session camera
	writers  []*io.PipeWriter
	closed   int // streams whose Close ran
	sessions []int64
	users    []string // user except
	onOpen   func()   // runs as a stream opens, before Open returns
}

func (f *fakeStreams) Open(ctx context.Context, user, session, camera int64) (*LiveStream, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.refuse != nil {
		return nil, f.refuse
	}
	f.opened = append(f.opened, fmt.Sprint(user, session, camera))
	if f.onOpen != nil {
		f.onOpen()
	}
	pr, pw := io.Pipe()
	f.writers = append(f.writers, pw)
	// Like go2rtc's reply, the stream ends with its request.
	context.AfterFunc(ctx, func() { pr.CloseWithError(ctx.Err()) })
	var once sync.Once
	return &LiveStream{Type: `video/mp4; codecs="avc1.640029,mp4a.40.2"`, Body: pr, Close: func() {
		once.Do(func() {
			pr.CloseWithError(errors.New("closed"))
			f.mu.Lock()
			defer f.mu.Unlock()
			f.closed++
		})
	}}, nil
}

func (f *fakeStreams) CloseSession(session int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sessions = append(f.sessions, session)
}

func (f *fakeStreams) CloseUser(user, except int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.users = append(f.users, fmt.Sprint(user, except))
}

func (f *fakeStreams) writer(i int) *io.PipeWriter {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.writers[i]
}

func (f *fakeStreams) closedCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.closed
}

// watch starts a stream the way the player does, and leaves its body open.
func (h *harness) watch(c *http.Client, path string, headers ...string) *http.Response {
	h.t.Helper()
	req, err := http.NewRequest("GET", h.srv.URL+path, nil)
	if err != nil {
		h.t.Fatal(err)
	}
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	res, err := c.Do(req)
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(func() { res.Body.Close() })
	return res
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func sessionID(h *harness, device string) int64 {
	h.t.Helper()
	return int64(h.count("SELECT id FROM login_session WHERE device = ?", device))
}

func TestLiveStreamRefusals(t *testing.T) {
	streams := &fakeStreams{}
	h := newHarnessWith(t, Config{Password: cheap, Streams: streams})
	h.addUser("alice", "correct horse battery")
	c := h.browser()
	expect(t, "logged out", h.do(c, "GET", "/live/1", nil), http.StatusUnauthorized, "Log in again")
	h.mustLogin(c, "alice", "correct horse battery", "Phone")
	expect(t, "cross-site", h.do(c, "GET", "/live/1", nil, "Sec-Fetch-Site", "cross-site"), http.StatusForbidden)
	expect(t, "not a camera", h.do(c, "GET", "/live/x", nil), http.StatusNotFound)
	streams.refuse = StreamRefusal{Status: http.StatusConflict, Message: "Live video plays only while monitoring is on."}
	expect(t, "off", h.do(c, "GET", "/live/1", nil), http.StatusConflict, "only while monitoring is on")
	streams.refuse = errors.New("go2rtc: 404 rtsp://user:secret@192.0.2.9/stream1")
	r := h.do(c, "GET", "/live/1", nil)
	expect(t, "go2rtc failed", r, http.StatusBadGateway, "couldn't start")
	if r.body != "The camera's video couldn't start. Try again.\n" {
		t.Errorf("go2rtc's failure reached the phone: %q", r.body)
	}
	expect(t, "posted", h.do(c, "POST", "/live/1", url.Values{}), http.StatusMethodNotAllowed)
	if len(streams.opened) != 0 {
		t.Errorf("opened %v", streams.opened)
	}

	h2 := newHarnessWith(t, Config{Password: cheap})
	h2.addUser("alice", "correct horse battery")
	c2 := h2.browser()
	h2.mustLogin(c2, "alice", "correct horse battery", "Phone")
	expect(t, "no live video", h2.do(c2, "GET", "/live/1", nil), http.StatusServiceUnavailable)
}

// The stream passes through as it arrives, and watching leaves nothing
// behind: no cookie, no session touched, no log line.
func TestLiveStreamPlays(t *testing.T) {
	streams := &fakeStreams{}
	h := newHarnessWith(t, Config{Password: cheap, Streams: streams})
	user := h.addUser("alice", "correct horse battery")
	c := h.browser()
	h.mustLogin(c, "alice", "correct horse battery", "Phone")
	session := sessionID(h, "Phone")
	h.clock.add(time.Hour) // a page now would touch the session
	seen := h.count("SELECT last_seen_at FROM login_session")
	h.logs.Reset()

	res := h.watch(c, "/live/2")
	if res.StatusCode != http.StatusOK || res.Header.Get("Content-Type") != `video/mp4; codecs="avc1.640029,mp4a.40.2"` ||
		res.Header.Get("Cache-Control") != "no-store" || res.Header.Get("Set-Cookie") != "" {
		t.Errorf("%d %v", res.StatusCode, res.Header)
	}
	if want := fmt.Sprint(user, session, 2); !slices.Equal(streams.opened, []string{want}) {
		t.Errorf("opened %v, want %s", streams.opened, want)
	}
	w := streams.writer(0)
	for _, part := range []string{"init", "frame1", "frame2"} {
		go w.Write([]byte(part))
		b := make([]byte, len(part))
		if _, err := io.ReadFull(res.Body, b); err != nil || string(b) != part {
			t.Fatalf("read %q, %v", b, err)
		}
	}
	w.Close()
	if b, err := io.ReadAll(res.Body); err != nil || len(b) != 0 {
		t.Errorf("after the end: %q, %v", b, err)
	}
	waitFor(t, "the stream to close", func() bool { return streams.closedCount() == 1 })
	if got := h.count("SELECT last_seen_at FROM login_session"); got != seen {
		t.Errorf("last_seen_at went from %d to %d", seen, got)
	}
	if h.logs.Len() != 0 {
		t.Errorf("logged:\n%s", h.logs)
	}
}

// A session that ends elsewhere ends its stream at the next check.
func TestLiveStreamEndsWithSession(t *testing.T) {
	defer func(d time.Duration) { streamCheckEvery = d }(streamCheckEvery)
	streamCheckEvery = 20 * time.Millisecond
	streams := &fakeStreams{}
	h := newHarnessWith(t, Config{Password: cheap, Streams: streams})
	user := h.addUser("alice", "correct horse battery")
	c := h.browser()
	h.mustLogin(c, "alice", "correct horse battery", "Phone")
	res := h.watch(c, "/live/1")
	if res.StatusCode != http.StatusOK {
		t.Fatal(res.Status)
	}
	if err := h.st.RevokeSession(context.Background(), h.clock.now(), user, sessionID(h, "Phone"), "session_revoked"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the stream to close", func() bool { return streams.closedCount() == 1 })
	if _, err := io.ReadAll(res.Body); err != nil {
		t.Errorf("reading to the end: %v", err)
	}
}

// A session that ends while its stream opens, too late for the stream to be
// closed with it, ends the stream all the same.
func TestLiveStreamSessionEndsWhileOpening(t *testing.T) {
	streams := &fakeStreams{}
	h := newHarnessWith(t, Config{Password: cheap, Streams: streams})
	user := h.addUser("alice", "correct horse battery")
	c := h.browser()
	h.mustLogin(c, "alice", "correct horse battery", "Phone")
	session := sessionID(h, "Phone")
	streams.onOpen = func() {
		if err := h.st.RevokeSession(context.Background(), h.clock.now(), user, session, "session_revoked"); err != nil {
			t.Error(err)
		}
	}
	expect(t, "ended while opening", h.do(c, "GET", "/live/1", nil), http.StatusUnauthorized, "Log in again")
	waitFor(t, "the stream to close", func() bool { return streams.closedCount() == 1 })
}

// A failing database neither ends a playing stream nor logs anything; a new
// stream waits until it works again.
func TestLiveStreamDatabaseFails(t *testing.T) {
	defer func(d time.Duration) { streamCheckEvery = d }(streamCheckEvery)
	streamCheckEvery = 20 * time.Millisecond
	streams := &fakeStreams{}
	h := newHarnessWith(t, Config{Password: cheap, Streams: streams})
	h.addUser("alice", "correct horse battery")
	c := h.browser()
	h.mustLogin(c, "alice", "correct horse battery", "Phone")
	if res := h.watch(c, "/live/1"); res.StatusCode != http.StatusOK {
		t.Fatal(res.Status)
	}
	h.logs.Reset()
	h.st.Close()
	time.Sleep(10 * streamCheckEvery)
	if n := streams.closedCount(); n != 0 {
		t.Errorf("%d streams closed", n)
	}
	expect(t, "a new stream", h.do(c, "GET", "/live/2", nil), http.StatusServiceUnavailable, "Try again")
	if h.logs.Len() != 0 {
		t.Errorf("logged:\n%s", h.logs)
	}
}

// Logging out, revoking a session, and changing the password close the
// streams of the sessions they end.
func TestLiveStreamClosedWithSessions(t *testing.T) {
	streams := &fakeStreams{}
	h := newHarnessWith(t, Config{Password: cheap, Streams: streams})
	user := h.addUser("alice", "correct horse battery")
	phone, laptop := h.browser(), h.browser()
	h.mustLogin(phone, "alice", "correct horse battery", "Phone")
	h.mustLogin(laptop, "alice", "correct horse battery", "Laptop")
	p, l := sessionID(h, "Phone"), sessionID(h, "Laptop")

	expect(t, "revoke", h.do(phone, "POST", fmt.Sprintf("/settings/sessions/%d/revoke", l), url.Values{}), http.StatusSeeOther)
	expect(t, "password", h.do(phone, "POST", "/settings/password",
		url.Values{"current": {"correct horse battery"}, "new": {"another long passphrase"}, "repeat": {"another long passphrase"}}),
		http.StatusSeeOther)
	expect(t, "logout", h.do(phone, "POST", "/logout", url.Values{}), http.StatusSeeOther)
	if !slices.Equal(streams.sessions, []int64{l, p}) {
		t.Errorf("sessions closed %v, want %d then %d", streams.sessions, l, p)
	}
	if want := fmt.Sprint(user, p); !slices.Equal(streams.users, []string{want}) {
		t.Errorf("people's streams closed %v, want %s", streams.users, want)
	}
}

// A phone that stops reading is let go, which ends go2rtc's side.
func TestLiveStreamStalledPhone(t *testing.T) {
	defer func(d time.Duration) { streamWriteWait = d }(streamWriteWait)
	streamWriteWait = 100 * time.Millisecond
	streams := &fakeStreams{}
	h := newHarnessWith(t, Config{Password: cheap, Streams: streams})
	h.addUser("alice", "correct horse battery")
	c := h.browser()
	h.mustLogin(c, "alice", "correct horse battery", "Phone")
	res := h.watch(c, "/live/1")
	if res.StatusCode != http.StatusOK {
		t.Fatal(res.Status)
	}
	w := streams.writer(0)
	go func() {
		chunk := make([]byte, 64<<10)
		for {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	}()
	// The phone reads nothing more. The test server then also spends up to 5 s
	// trying to end TLS politely; the hub, behind Caddy, speaks plain HTTP.
	waitFor(t, "the stalled stream to close", func() bool { return streams.closedCount() == 1 })
}
