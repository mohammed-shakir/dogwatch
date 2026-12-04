package web

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"dogwatch/hub/internal/push"
)

// fakePush is a push service answering with the queued statuses, then 201.
type fakePush struct {
	*httptest.Server
	mu       sync.Mutex
	statuses []int
	headers  []http.Header
}

func newFakePush(t *testing.T) *fakePush {
	f := &fakePush{}
	f.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.headers = append(f.headers, r.Header.Clone())
		status := http.StatusCreated
		if len(f.statuses) > 0 {
			status, f.statuses = f.statuses[0], f.statuses[1:]
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakePush) answer(statuses ...int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.statuses = statuses
}

func newPushHarness(t *testing.T) (*harness, *fakePush, *atomic.Int32, push.Keys) {
	t.Helper()
	keys, err := push.Init(t.TempDir(), "https://hub.example:8443")
	if err != nil {
		t.Fatal(err)
	}
	f := newFakePush(t)
	changes := &atomic.Int32{}
	h := newHarnessWith(t, Config{
		Password:    cheap,
		Push:        push.NewSender(keys, f.Client()),
		PushChanged: func() { changes.Add(1) },
	})
	return h, f, changes, keys
}

// subscription is what a browser's PushSubscription.toJSON() gives.
func subscription(t *testing.T, endpoint string) (string, string) {
	key, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	auth := base64.RawURLEncoding.EncodeToString([]byte(rand.Text())[:16])
	return fmt.Sprintf(`{"endpoint":%q,"expirationTime":null,"keys":{"p256dh":%q,"auth":%q}}`,
		endpoint, base64.RawURLEncoding.EncodeToString(key.PublicKey().Bytes()), auth), auth
}

// pointAt gives a device's session a push address at endpoint, bypassing the
// check that only accepts real push services.
func (h *harness) pointAt(userID int64, device, endpoint string) int64 {
	h.t.Helper()
	session := int64(h.count("SELECT id FROM login_session WHERE user_id = ? AND device = ? AND revoked_at IS NULL", userID, device))
	body, _ := subscription(h.t, endpoint)
	var in struct {
		Keys struct{ P256dh, Auth string }
	}
	json.Unmarshal([]byte(body), &in)
	if _, err := h.st.SavePush(context.Background(), h.clock.now(), userID, session, endpoint, in.Keys.P256dh, in.Keys.Auth); err != nil {
		h.t.Fatal(err)
	}
	return session
}

func TestPushOffOnTheHub(t *testing.T) {
	h := newHarness(t, cheap)
	h.addUser("alice", "correct horse battery")
	c := h.browser()
	h.mustLogin(c, "alice", "correct horse battery", "iPhone app")
	expect(t, "settings", h.do(c, "GET", "/settings", nil), 200, "Notifications are not set up on the hub.")
	body, _ := subscription(t, "https://web.push.apple.com/x")
	if r := h.send(c, "POST", "/settings/push", "application/json", strings.NewReader(body)); r.code != http.StatusNotFound {
		t.Errorf("subscribing with push off: %d", r.code)
	}
}

func TestPushSettings(t *testing.T) {
	h, svc, changes, keys := newPushHarness(t)
	alice := h.addUser("alice", "correct horse battery")
	h.addUser("bob", "correct horse battery")
	phone, laptop, bobs := h.browser(), h.browser(), h.browser()
	h.mustLogin(phone, "alice", "correct horse battery", "iPhone app")
	h.mustLogin(laptop, "alice", "correct horse battery", "Laptop")
	h.mustLogin(bobs, "bob", "correct horse battery", "Android app")

	r := h.do(phone, "GET", "/settings", nil)
	expect(t, "settings before", r, 200, `data-key="`+keys.PublicKey+`"`, `class="push-on"`, "None of your devices has notifications on.")

	body, secret := subscription(t, "https://web.push.apple.com/QGuQyavXutnMH3")
	post := func(c *http.Client, contentType, body string, headers ...string) int {
		return h.send(c, "POST", "/settings/push", contentType, strings.NewReader(body), headers...).code
	}
	for what, code := range map[string]int{
		"a form":         post(phone, "application/x-www-form-urlencoded", "endpoint=x"),
		"cross-site":     post(phone, "application/json", body, "Sec-Fetch-Site", "cross-site"),
		"logged out":     post(h.browser(), "application/json", body),
		"not JSON":       post(phone, "application/json", "{"),
		"too big":        post(phone, "application/json", `{"endpoint":"`+strings.Repeat("x", 5000)+`"}`),
		"an inner host":  post(phone, "application/json", strings.Replace(body, "web.push.apple.com", "192.0.2.1", 1)),
		"plain http":     post(phone, "application/json", strings.Replace(body, "https:", "http:", 1)),
		"the hub itself": post(phone, "application/json", strings.Replace(body, "https://web.push.apple.com", h.srv.URL, 1)),
	} {
		want := map[string]int{"a form": 415, "cross-site": 403, "logged out": 303}[what]
		if want == 0 {
			want = 400
		}
		if code != want {
			t.Errorf("subscribing with %s: %d, want %d", what, code, want)
		}
	}
	if n := h.count("SELECT count(*) FROM push_subscription"); n != 0 || changes.Load() != 0 {
		t.Fatalf("refused requests stored %d addresses, %d changes", n, changes.Load())
	}

	if code := post(phone, "application/json", body); code != http.StatusNoContent {
		t.Fatalf("subscribing: %d", code)
	}
	if changes.Load() != 1 || h.count("SELECT count(*) FROM push_subscription WHERE disabled_at IS NULL AND user_id = ?", alice) != 1 {
		t.Errorf("after subscribing: %d changes", changes.Load())
	}
	r = h.do(phone, "GET", "/settings", nil)
	expect(t, "settings on the phone", r, 200, "Notifications are on for this device.", "Turn off on this device", "iPhone app", "this device", "Send test")
	if strings.Contains(r.body, "QGuQyavXutnMH3") || strings.Contains(r.body, secret) {
		t.Error("the settings page shows the push address or its secret")
	}
	expect(t, "settings on the laptop", h.do(laptop, "GET", "/settings", nil), 200, `class="push-on"`, "iPhone app", "Send test")

	// The phone's address now points at the fake service, so tests can be sent.
	h.pointAt(alice, "iPhone app", svc.URL+"/phone")
	id := h.count("SELECT id FROM push_subscription WHERE disabled_at IS NULL AND user_id = ?", alice)

	r = h.do(laptop, "POST", fmt.Sprintf("/settings/push/%d/test", id), url.Values{})
	loc := r.header.Get("Location")
	if r.code != http.StatusSeeOther || !strings.HasPrefix(loc, "/settings?done=test&ms=") {
		t.Fatalf("test push: %d %s", r.code, loc)
	}
	if got := svc.headers[0]; got.Get("Urgency") != "high" || got.Get("TTL") != "600" || got.Get("Topic") != "test" {
		t.Errorf("test push headers: %v", got)
	}
	expect(t, "after a test", h.do(laptop, "GET", loc, nil), 200, "Test sent. The push service accepted it in")
	if h.count("SELECT count(*) FROM push_subscription WHERE id = ? AND last_ok_at IS NOT NULL", id) != 1 {
		t.Error("the success wasn't recorded")
	}

	if r := h.do(bobs, "POST", fmt.Sprintf("/settings/push/%d/test", id), url.Values{}); r.code != http.StatusNotFound {
		t.Errorf("bob testing alice's phone: %d", r.code)
	}

	svc.answer(503)
	r = h.do(laptop, "POST", fmt.Sprintf("/settings/push/%d/test", id), url.Values{})
	expect(t, "a failing service", h.do(laptop, "GET", r.header.Get("Location"), nil), 200, "the push service answered 503")

	before := changes.Load()
	svc.answer(410)
	r = h.do(laptop, "POST", fmt.Sprintf("/settings/push/%d/test", id), url.Values{})
	expect(t, "a dropped subscription", h.do(laptop, "GET", r.header.Get("Location"), nil), 200, "no longer accepts notifications")
	if h.count("SELECT count(*) FROM push_subscription WHERE disabled_at IS NULL") != 0 || changes.Load() != before+1 {
		t.Error("a dead address stayed on, or the address file wasn't told")
	}

	// Turning off, logging out, and revoking all end a phone's notifications
	// and update the address file.
	h.pointAt(alice, "iPhone app", svc.URL+"/phone2")
	before = changes.Load()
	if r := h.do(phone, "POST", "/settings/push/off", url.Values{}); r.header.Get("Location") != "/settings?done=pushoff" {
		t.Errorf("turning off: %d %s", r.code, r.header.Get("Location"))
	}
	if h.count("SELECT count(*) FROM push_subscription WHERE disabled_at IS NULL") != 0 || changes.Load() != before+1 {
		t.Error("turning off left the address on")
	}
	phoneSession := h.pointAt(alice, "iPhone app", svc.URL+"/phone3")
	before = changes.Load()
	h.do(laptop, "POST", fmt.Sprintf("/settings/sessions/%d/revoke", phoneSession), url.Values{})
	if h.count("SELECT count(*) FROM push_subscription WHERE disabled_at IS NULL") != 0 || changes.Load() != before+1 {
		t.Error("revoking the phone left its address on")
	}
	before = changes.Load()
	h.do(laptop, "POST", "/logout", url.Values{})
	if changes.Load() != before+1 {
		t.Error("logging out didn't update the address file")
	}

	if strings.Contains(h.logs.String(), "push.example") || strings.Contains(h.logs.String(), svc.URL) {
		t.Errorf("a push address reached the log:\n%s", h.logs.String())
	}
}
