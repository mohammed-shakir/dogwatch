package app

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"dogwatch/hub/internal/push"
	"dogwatch/hub/internal/store"
)

var t0 = time.Date(2000, 1, 3, 12, 0, 0, 0, time.UTC)

// A valid phone key and secret, as a browser sends them.
const (
	testP256dh = "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcxaOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4"
	testAuth   = "BTBZMqHH6r4Tts7J_aSIgg"
)

// pushService answers with the statuses queued per path, then 201.
type pushService struct {
	*httptest.Server
	mu       sync.Mutex
	statuses map[string][]int
	hits     map[string]int
}

func newPushService(t *testing.T, statuses map[string][]int) *pushService {
	s := &pushService{statuses: statuses, hits: map[string]int{}}
	s.Server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.hits[r.URL.Path]++
		status := http.StatusCreated
		if q := s.statuses[r.URL.Path]; len(q) > 0 {
			status, s.statuses[r.URL.Path] = q[0], q[1:]
		}
		w.WriteHeader(status)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *pushService) sender(k push.Keys) *push.Sender {
	sn := push.NewSender(k, s.Client())
	sn.RetryWait = time.Millisecond
	return sn
}

func openStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

// subscribe adds an account with a logged-in device that has notifications on.
func subscribe(t *testing.T, st *store.Store, username, device, endpoint string) (userID, sessionID, pushID int64) {
	t.Helper()
	ctx := context.Background()
	userID, err := st.CreateUser(ctx, t0, username, strings.ToUpper(username), "$argon2id$x")
	if err != nil {
		t.Fatal(err)
	}
	sessionID, _ = st.CreateSession(ctx, t0, userID, bytes.Repeat([]byte(username[:1]), 32), device, t0.Add(time.Hour))
	pushID, err = st.SavePush(ctx, t0, userID, sessionID, endpoint, testP256dh, testAuth)
	if err != nil {
		t.Fatal(err)
	}
	return
}

func TestAddressFileHoldsOnlyAddresses(t *testing.T) {
	st := openStore(t)
	dir := t.TempDir()
	ctx := context.Background()
	_, aliceSession, _ := subscribe(t, st, "alice", "Alice's iPhone app", "https://web.push.apple.com/QGuQyavXutnMH3")
	subscribe(t, st, "bob", "Bob's Android app", "https://fcm.googleapis.com/fcm/send/c1KrmpTuRm")

	f := newAddressFile(st, dir)
	if err := f.sync(ctx); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "subscriptions.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var entries []map[string]string
	if err := json.Unmarshal(raw, &entries); err != nil {
		t.Fatalf("%s: %v", raw, err)
	}
	if len(entries) != 2 {
		t.Fatalf("%d entries, want 2: %s", len(entries), raw)
	}
	for _, e := range entries {
		if len(e) != 3 || e["endpoint"] == "" || e["p256dh"] != testP256dh || e["auth"] != testAuth {
			t.Errorf("an entry holds more or less than its endpoint and keys: %v", e)
		}
	}
	for _, s := range []string{"alice", "ALICE", "bob", "BOB", "iPhone", "Android", "argon2id", `"id"`, "user", "session", "device", "created", "2000"} {
		if strings.Contains(string(raw), s) {
			t.Errorf("the address file contains %q:\n%s", s, raw)
		}
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Errorf("the address file has mode %v", fi.Mode().Perm())
	}

	// A change made by another process, such as hub user passwd, shows up at
	// the next check; an unchanged list leaves the file alone.
	st.DisablePush(ctx, t0, 1, aliceSession)
	before, _ := os.Stat(path)
	time.Sleep(10 * time.Millisecond)
	f.sync(ctx)
	list, _ := push.ReadAddresses(dir)
	if len(list) != 1 || list[0].Endpoint != "https://fcm.googleapis.com/fcm/send/c1KrmpTuRm" {
		t.Errorf("after alice turned off: %+v", list)
	}
	after, _ := os.Stat(path)
	f.sync(ctx)
	if again, _ := os.Stat(path); !again.ModTime().Equal(after.ModTime()) || after.ModTime().Equal(before.ModTime()) {
		t.Error("the file was rewritten without a change, or not rewritten after one")
	}
}

func TestServeWritesTheAddressFile(t *testing.T) {
	st := openStore(t)
	dir := t.TempDir()
	keys, err := push.Init(dir, "https://hub.example:8443")
	if err != nil {
		t.Fatal(err)
	}
	subscribe(t, st, "alice", "iPhone app", "https://web.push.apple.com/alice")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, ln, st, Config{Push: Push{Sender: push.NewSender(keys, nil), Dir: dir}}) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if list, _ := push.ReadAddresses(dir); len(list) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Serve didn't write the address file")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestBootNotice(t *testing.T) {
	dir := t.TempDir()
	push.Init(dir, "https://hub.example:8443")
	// The first phone's service fails twice, as while the Pi's DNS starts;
	// the second phone dropped its subscription.
	srv := newPushService(t, map[string][]int{"/a": {503, 403}, "/b": {410}})
	push.WriteAddresses(dir, []push.Address{
		{Endpoint: srv.URL + "/a", P256dh: testP256dh, Auth: testAuth},
		{Endpoint: srv.URL + "/b", P256dh: testP256dh, Auth: testAuth},
	})
	var out bytes.Buffer
	err := BootNotice(context.Background(), dir, srv.sender, &out)
	if err == nil || !strings.Contains(out.String(), "sent to 1 of 2 phones") || !strings.Contains(out.String(), "phone 2 of 2") {
		t.Errorf("BootNotice: %v\n%s", err, out.String())
	}
	if srv.hits["/a"] != 3 || srv.hits["/b"] != 1 {
		t.Errorf("attempts: %v; want 3 for the slow one, 1 for the dead one", srv.hits)
	}
	if strings.Contains(out.String(), srv.URL) {
		t.Errorf("the report shows an address:\n%s", out.String())
	}
	if bootMessage().Body != "Pi restarted. Unlock to resume monitoring." {
		t.Errorf("boot message: %q", bootMessage().Body)
	}

	// It gives up when its time is up.
	srv = newPushService(t, map[string][]int{"/a": {503, 503, 503, 503, 503, 503, 503, 503, 503, 503, 503, 503}})
	push.WriteAddresses(dir, []push.Address{{Endpoint: srv.URL + "/a", P256dh: testP256dh, Auth: testAuth}})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	slow := func(k push.Keys) *push.Sender { s := srv.sender(k); s.RetryWait = 20 * time.Millisecond; return s }
	if err := BootNotice(ctx, dir, slow, &out); err == nil {
		t.Error("BootNotice reported success after running out of time")
	}

	// No phones, no error.
	empty := t.TempDir()
	push.Init(empty, "https://hub.example:8443")
	out.Reset()
	if err := BootNotice(context.Background(), empty, srv.sender, &out); err != nil || !strings.Contains(out.String(), "no phone") {
		t.Errorf("no address file: %v, %q", err, out.String())
	}
}

func TestUnlockNotice(t *testing.T) {
	st := openStore(t)
	dir := t.TempDir()
	keys, _ := push.Init(dir, "https://hub.example:8443")
	srv := newPushService(t, map[string][]int{"/a": {503}, "/b": {410}})
	alice, _, a := subscribe(t, st, "alice", "iPhone app", srv.URL+"/a")
	bob, _, b := subscribe(t, st, "bob", "Android app", srv.URL+"/b")

	var out bytes.Buffer
	if err := UnlockNotice(context.Background(), st, srv.sender(keys), &out); err == nil || !strings.Contains(out.String(), "sent to 1 of 2 phones") {
		t.Errorf("UnlockNotice: %v\n%s", err, out.String())
	}
	ctx := context.Background()
	if p, err := st.PushAddressOf(ctx, alice, a); err != nil || p.LastOKAt.IsZero() {
		t.Errorf("alice's phone: %+v, %v", p, err)
	}
	if _, err := st.PushAddressOf(ctx, bob, b); err == nil {
		t.Error("bob's dead address is still on")
	}
	if off, on := unlockMessage(false).Body, unlockMessage(true).Body; off != "Unlocked. Monitoring is off." ||
		on != "Unlocked. Monitoring is turning back on." {
		t.Errorf("unlock messages: %q, %q", off, on)
	}
}
